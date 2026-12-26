package claude

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// AgentSpan represents a single agent task extracted from a session transcript.
type AgentSpan struct {
	SessionID    string        `json:"session_id"`
	ProjectHash  string        `json:"project_hash"`
	AgentType    string        `json:"agent_type"`
	Description  string        `json:"description"`
	Prompt       string        `json:"prompt"`
	Background   bool          `json:"background"`
	LaunchedAt   time.Time     `json:"launched_at"`
	CompletedAt  time.Time     `json:"completed_at"`
	Duration     time.Duration `json:"duration"`
	Killed       bool          `json:"killed"`
	Success      bool          `json:"success"`
	ResultLength int           `json:"result_length"`
	ToolUseID    string        `json:"tool_use_id"`
	TotalTokens  int           `json:"total_tokens"`
}

// ParseSessionTranscripts scans all JSONL files under claudeDir/projects/
// and extracts AgentSpan data from Agent or Task tool_use / tool_result pairs.
func ParseSessionTranscripts(claudeDir string) ([]AgentSpan, error) {
	projectsDir := filepath.Join(claudeDir, "projects")
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var allSpans []AgentSpan

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		projectHash := entry.Name()
		dirPath := filepath.Join(projectsDir, projectHash)

		files, err := os.ReadDir(dirPath)
		if err != nil {
			continue
		}

		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}

			filePath := filepath.Join(dirPath, f.Name())
			spans, err := ParseSingleTranscript(filePath)
			if err != nil {
				continue
			}

			// Fill in project hash for all spans.
			for i := range spans {
				spans[i].ProjectHash = projectHash
			}

			allSpans = append(allSpans, spans...)
		}
	}

	return allSpans, nil
}

// ParseSingleTranscript parses one JSONL file and returns agent spans.
func ParseSingleTranscript(path string) ([]AgentSpan, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	// Derive session ID from the filename (strip .jsonl extension).
	sessionID := strings.TrimSuffix(filepath.Base(path), ".jsonl")

	// Track pending Task launches by tool_use_id.
	pending := make(map[string]*pendingTask)

	// Track killed task IDs (from TaskStop). TaskStop's task_id field
	// corresponds to the agentId in progress messages. We map agentId
	// back to tool_use_id via the progress entries.
	killedAgentIDs := make(map[string]bool)

	// Map agentId -> tool_use_id from progress entries.
	agentToToolUse := make(map[string]string)

	// Real completion data for background agents, keyed by tool_use_id.
	taskNotifications := make(map[string]taskNotification)

	var spans []AgentSpan

	scanner := bufio.NewScanner(f)
	// Increase buffer for long JSONL lines (up to 10MB).
	scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()

		var entry TranscriptEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}

		switch entry.Type {
		case "assistant":
			processAssistantEntry(&entry, sessionID, pending, killedAgentIDs)
		case "user":
			processUserEntry(&entry, pending, &spans)
		case "progress":
			processProgressEntry(&entry, agentToToolUse)
		case "queue-operation":
			processQueueOperationEntry(&entry, taskNotifications)
		}
	}

	// Mark killed tasks using the agentId -> toolUseId mapping.
	for agentID := range killedAgentIDs {
		if toolUseID, ok := agentToToolUse[agentID]; ok {
			// Find the span and mark it killed.
			for i := range spans {
				if spans[i].ToolUseID == toolUseID {
					spans[i].Killed = true
					spans[i].Success = false
					break
				}
			}
			// Also check pending (may not have completed).
			if p, ok := pending[toolUseID]; ok {
				p.span.Killed = true
				p.span.Success = false
			}
		}
	}

	// Any remaining pending tasks never got a result — mark them incomplete.
	for _, p := range pending {
		p.span.Success = false
		spans = append(spans, p.span)
	}

	// Backfill real completion times for background agents. Background task
	// tool_results fire at launch time, so CompletedAt/Duration from
	// processUserEntry is inaccurate. queue-operation/enqueue entries carry
	// the real timestamp, duration_ms, and total_tokens.
	for i := range spans {
		if n, ok := taskNotifications[spans[i].ToolUseID]; ok {
			if !n.completedAt.IsZero() {
				spans[i].CompletedAt = n.completedAt
				if !spans[i].LaunchedAt.IsZero() {
					spans[i].Duration = n.completedAt.Sub(spans[i].LaunchedAt)
				}
			}
			if n.totalTokens > 0 {
				spans[i].TotalTokens = n.totalTokens
			}
		}
	}

	return spans, nil
}

// TranscriptEntry is the top-level structure of a JSONL line.
type TranscriptEntry struct {
	Type            string          `json:"type"`
	Timestamp       string          `json:"timestamp"`
	SessionID       string          `json:"sessionId"`
	Cwd             string          `json:"cwd"` // present on the SessionStart progress entry
	Message         json.RawMessage `json:"message"`
	Data            json.RawMessage `json:"data"`
	ParentToolUseID string          `json:"parentToolUseID"`
	Operation       string          `json:"operation"` // queue-operation: "enqueue" | "dequeue"
	Content         string          `json:"content"`   // queue-operation: raw text content
}

// AssistantMessage represents an assistant-role message.
type AssistantMessage struct {
	Role    string         `json:"role"`
	Content []ContentBlock `json:"content"`
}

// UserMessage represents a user-role message.
type UserMessage struct {
	Role    string         `json:"role"`
	Content []ContentBlock `json:"content"`
}

// ContentBlock represents a single content block (tool_use, tool_result, text).
type ContentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Text      string          `json:"text"`
}

// taskInput represents the input fields of an Agent or Task tool_use.
type taskInput struct {
	SubagentType    string `json:"subagent_type"`
	Description     string `json:"description"`
	Prompt          string `json:"prompt"`
	RunInBackground bool   `json:"run_in_background"`
}

// taskStopInput represents the input fields of a TaskStop tool_use.
type taskStopInput struct {
	TaskID string `json:"task_id"`
}

// progressData represents the data field of a progress entry.
type progressData struct {
	AgentID string `json:"agentId"`
	Type    string `json:"type"`
}

type pendingTask struct {
	span AgentSpan
}

// taskNotification holds real completion data for background agents, extracted
// from queue-operation/enqueue entries. Background task tool_results fire at
// launch time (not completion), so the real CompletedAt and TotalTokens live
// in these notification entries.
type taskNotification struct {
	completedAt time.Time
	totalTokens int
}

func isAgentTool(name string) bool {
	return name == "Agent" || name == "Task"
}

// processAssistantEntry extracts agent launches and TaskStop calls.
func processAssistantEntry(entry *TranscriptEntry, sessionID string, pending map[string]*pendingTask, killedAgentIDs map[string]bool) {
	if entry.Message == nil {
		return
	}

	var msg AssistantMessage
	if err := json.Unmarshal(entry.Message, &msg); err != nil {
		return
	}

	ts := ParseTimestamp(entry.Timestamp)

	for _, block := range msg.Content {
		switch {
		case block.Type == "tool_use" && isAgentTool(block.Name):
			var input taskInput
			if err := json.Unmarshal(block.Input, &input); err != nil {
				continue
			}

			prompt := input.Prompt
			if len(prompt) > 200 {
				prompt = prompt[:200]
			}

			agentType := input.SubagentType
			if agentType == "" {
				agentType = "general-purpose"
			}

			pending[block.ID] = &pendingTask{
				span: AgentSpan{
					SessionID:   sessionID,
					AgentType:   agentType,
					Description: input.Description,
					Prompt:      prompt,
					Background:  input.RunInBackground,
					LaunchedAt:  ts,
					ToolUseID:   block.ID,
					Success:     true, // assume success until proven otherwise
				},
			}

		case block.Type == "tool_use" && block.Name == "TaskStop":
			var input taskStopInput
			if err := json.Unmarshal(block.Input, &input); err != nil {
				continue
			}
			if input.TaskID != "" {
				killedAgentIDs[input.TaskID] = true
			}
		}
	}
}

// processUserEntry handles user-type entries, looking for tool_result blocks
// that complete a pending Task.
func processUserEntry(entry *TranscriptEntry, pending map[string]*pendingTask, spans *[]AgentSpan) {
	if entry.Message == nil {
		return
	}

	var msg UserMessage
	if err := json.Unmarshal(entry.Message, &msg); err != nil {
		return
	}

	ts := ParseTimestamp(entry.Timestamp)

	for _, block := range msg.Content {
		if block.Type != "tool_result" {
			continue
		}

		p, ok := pending[block.ToolUseID]
		if !ok {
			continue
		}

		p.span.CompletedAt = ts
		if !p.span.LaunchedAt.IsZero() && !ts.IsZero() {
			p.span.Duration = ts.Sub(p.span.LaunchedAt)
		}

		// Determine result length from the content.
		p.span.ResultLength = resultContentLength(block.Content, block.Text)

		// Check for error.
		if block.IsError {
			p.span.Success = false
		}

		*spans = append(*spans, p.span)
		delete(pending, block.ToolUseID)
	}
}

// processProgressEntry handles progress-type entries, mapping agentId to
// the parentToolUseID so we can correlate TaskStop calls.
func processProgressEntry(entry *TranscriptEntry, agentToToolUse map[string]string) {
	if entry.Data == nil || entry.ParentToolUseID == "" {
		return
	}

	var data progressData
	if err := json.Unmarshal(entry.Data, &data); err != nil {
		return
	}

	if data.AgentID != "" && data.Type == "agent_progress" {
		agentToToolUse[data.AgentID] = entry.ParentToolUseID
	}
}

// processQueueOperationEntry handles queue-operation entries with operation
// "enqueue". These carry real completion data for background Task agents inside
// a <task-notification> XML block in the Content field: tool_use_id, duration_ms,
// and total_tokens. The entry's Timestamp is the true completion time.
func processQueueOperationEntry(entry *TranscriptEntry, notifications map[string]taskNotification) {
	if entry.Operation != "enqueue" || entry.Content == "" {
		return
	}

	toolUseID := extractXMLTag(entry.Content, "tool-use-id")
	if toolUseID == "" {
		return
	}

	n := taskNotification{
		completedAt: ParseTimestamp(entry.Timestamp),
	}

	if raw := extractXMLTag(entry.Content, "total_tokens"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			n.totalTokens = v
		}
	}

	notifications[toolUseID] = n
}

// extractXMLTag returns the text content of the first occurrence of <tag>…</tag>
// in s, or "" if not found. Uses simple string search — no XML parser needed
// since the content format is controlled and well-structured.
func extractXMLTag(s, tag string) string {
	open := "<" + tag + ">"
	close := "</" + tag + ">"
	start := strings.Index(s, open)
	if start == -1 {
		return ""
	}
	start += len(open)
	end := strings.Index(s[start:], close)
	if end == -1 {
		return ""
	}
	return strings.TrimSpace(s[start : start+end])
}

// resultContentLength computes the total text length of a tool_result's content.
func resultContentLength(raw json.RawMessage, text string) int {
	if text != "" {
		return len(text)
	}
	if raw == nil {
		return 0
	}

	// Content can be a string or an array of content blocks.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return len(s)
	}

	var blocks []ContentBlock
	if err := json.Unmarshal(raw, &blocks); err == nil {
		total := 0
		for _, b := range blocks {
			total += len(b.Text)
		}
		return total
	}

	return len(raw)
}

// WalkTranscriptEntries calls fn for every parsed JSONL entry across all
// session transcripts found under claudeDir/projects/. Each entry is passed
// along with its session ID (derived from the JSONL filename) and the project
// hash (the directory name under projects/).
func WalkTranscriptEntries(claudeDir string, fn func(entry TranscriptEntry, sessionID string, projectHash string)) error {
	projectsDir := filepath.Join(claudeDir, "projects")
	projectDirs, err := os.ReadDir(projectsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	for _, projEntry := range projectDirs {
		if !projEntry.IsDir() {
			continue
		}
		projectHash := projEntry.Name()
		dirPath := filepath.Join(projectsDir, projectHash)

		files, err := os.ReadDir(dirPath)
		if err != nil {
			continue
		}

		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
				continue
			}

			filePath := filepath.Join(dirPath, f.Name())
			sessionID := strings.TrimSuffix(f.Name(), ".jsonl")

			file, err := os.Open(filePath)
			if err != nil {
				continue
			}

			scanner := bufio.NewScanner(file)
			scanner.Buffer(make([]byte, 0, 64*1024), 10*1024*1024)

			for scanner.Scan() {
				var entry TranscriptEntry
				if err := json.Unmarshal(scanner.Bytes(), &entry); err != nil {
					continue
				}
				fn(entry, sessionID, projectHash)
			}
			_ = file.Close()
		}
	}

	return nil
}

// ParseTimestamp parses an ISO 8601 timestamp string. It tries RFC3339Nano,
// RFC3339, and a plain datetime format without timezone. Returns the zero time
// if the string is empty or cannot be parsed by any supported format.
func ParseTimestamp(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
		if err != nil {
			// Fallback for datetime strings without a timezone suffix.
			t, err = time.Parse("2006-01-02T15:04:05", s)
			if err != nil {
				return time.Time{}
			}
		}
	}
	return t
}
