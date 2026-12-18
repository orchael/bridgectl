package claudehooks

import (
	"bufio"
	"crypto/hmac"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

type transcriptBinding struct {
	project, session, providerPrompt, prompt, mac string
}

func bindTranscript(project string, event Event, mac string) transcriptBinding {
	if !filepath.IsAbs(project) || uuid.Validate(event.SessionID) != nil || uuid.Validate(event.ProviderPromptID) != nil ||
		event.TranscriptPath != filepath.Join(project, event.SessionID+".jsonl") {
		return transcriptBinding{}
	}
	return transcriptBinding{project, event.SessionID, event.ProviderPromptID, event.PromptID, mac}
}

// InterruptConfirmed reads only the project file selected by the verified submit.
func (o *Observer) InterruptConfirmed(prompt string, after time.Time, title string) bool {
	o.mu.Lock()
	b := o.state.transcript
	o.mu.Unlock()
	if b.prompt != prompt || b.project == "" || after.IsZero() || title == "" {
		return false
	}
	canonical, err := filepath.EvalSymlinks(b.project)
	if err != nil || canonical != b.project {
		return false
	}
	root, err := os.OpenRoot(b.project)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	name := b.session + ".jsonl"
	info, err := root.Lstat(name)
	const maxTranscript = 4 << 20
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxTranscript {
		return false
	}
	file, err := root.Open(name)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return false
	}
	limited := &io.LimitedReader{R: file, N: maxTranscript + 1}
	ok := transcriptInterrupted(limited, b, o.promptKey, after, title)
	o.mu.Lock()
	defer o.mu.Unlock()
	return ok && limited.N > 0 && o.state.transcript == b
}

type transcriptRecord struct {
	Type, Subtype, UUID, ParentUUID, SessionID, PromptID, InterruptedMessageID, LeafUUID, AITitle string
	IsSidechain, IsAbortedMidStream                                                               bool
	Timestamp                                                                                     time.Time
	Message                                                                                       struct {
		ID, Role   string
		StopReason json.RawMessage `json:"stop_reason"`
		Content    json.RawMessage
	}
}

func transcriptInterrupted(reader io.Reader, b transcriptBinding, key []byte, after time.Time, title string) bool {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 16<<10), 256<<10)
	var parent, messageID, abortedID, marker, leaf, observedTitle string
	var assistantAt, abortedAt time.Time
	seen := make(map[string]struct{})
	for scanner.Scan() {
		var r transcriptRecord
		if json.Unmarshal(scanner.Bytes(), &r) != nil {
			return false
		}
		if r.SessionID != b.session || r.IsSidechain {
			continue
		}
		switch r.Type {
		case "ai-title":
			observedTitle = r.AITitle
		case "last-prompt":
			leaf = r.LeafUUID
		}
		if r.UUID == "" {
			continue
		}
		if parent == "" {
			var prompt string
			if r.Type == "user" && r.Message.Role == "user" && r.PromptID == b.providerPrompt &&
				json.Unmarshal(r.Message.Content, &prompt) == nil && hmac.Equal([]byte(promptMAC(key, prompt)), []byte(b.mac)) {
				parent = r.UUID
				seen[r.UUID] = struct{}{}
			}
			continue
		}
		// Refuse branch ambiguity, later activity, and any completion record.
		if _, duplicate := seen[r.UUID]; duplicate || r.ParentUUID != parent || marker != "" {
			return false
		}
		seen[r.UUID] = struct{}{}
		parent = r.UUID
		switch r.Type {
		case "attachment":
			if messageID != "" {
				return false
			}
		case "assistant":
			if abortedID != "" || r.Message.Role != "assistant" ||
				string(r.Message.StopReason) != "null" || r.Message.ID == "" ||
				r.Timestamp.IsZero() || r.Timestamp.Before(assistantAt) ||
				(messageID != "" && messageID != r.Message.ID) {
				return false
			}
			messageID, assistantAt = r.Message.ID, r.Timestamp
			if !r.IsAbortedMidStream {
				// The captured streaming message had a preceding thinking
				// record with the same message ID. No other intermediate
				// assistant block can establish the observed abort.
				var blocks []struct{ Type string }
				if json.Unmarshal(r.Message.Content, &blocks) != nil || len(blocks) != 1 || blocks[0].Type != "thinking" {
					return false
				}
				continue
			}
			if r.Timestamp.Before(after) {
				return false
			}
			abortedID, abortedAt = r.Message.ID, r.Timestamp
		case "user":
			var blocks []struct{ Type, Text string }
			if abortedID == "" || r.Message.Role != "user" || r.PromptID != b.providerPrompt ||
				r.InterruptedMessageID != abortedID || !r.Timestamp.After(abortedAt) ||
				json.Unmarshal(r.Message.Content, &blocks) != nil || len(blocks) != 1 ||
				blocks[0].Type != "text" || blocks[0].Text != "[Request interrupted by user]" {
				return false
			}
			marker = r.UUID
		default:
			return false
		}
	}
	return scanner.Err() == nil && marker != "" && marker == leaf && observedTitle == title
}
