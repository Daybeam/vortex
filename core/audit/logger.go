package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"sync"
	"time"
)

type AuditLogger struct {
	mu       sync.Mutex
	filePath string
	prevHash string
}

type AuditEntry struct {
	Timestamp  string   `json:"ts"`
	Action     string   `json:"action"`
	TaskID     string   `json:"task_id"`
	StepID     string   `json:"step_id"`
	DecisionID string   `json:"decision_id"`
	Type       string   `json:"type,omitempty"`
	Choice     string   `json:"choice,omitempty"`
	Options    []string `json:"options,omitempty"`
	PrevHash   string   `json:"prev_hash"`
	ThisHash   string   `json:"hash"`

	ArgsHash string `json:"args_hash,omitempty"`
	Template string `json:"template,omitempty"`
	Receipt  string `json:"receipt,omitempty"`
	Approver string `json:"approver,omitempty"`
}

func NewAuditLogger(filePath string) *AuditLogger {
	al := &AuditLogger{filePath: filePath}
	if data, err := os.ReadFile(filePath); err == nil && len(data) > 0 {
		lines := splitLastLine(string(data))
		if lines != "" {
			var entry AuditEntry
			if json.Unmarshal([]byte(lines), &entry) == nil {
				al.prevHash = entry.ThisHash
			}
		}
	}
	return al
}

func (al *AuditLogger) Log(action, taskID, stepID, decisionID string, dtype, choice string, options []string) error {
	if al == nil || al.filePath == "" {
		return nil
	}
	entry := AuditEntry{
		Timestamp:  time.Now().UTC().Format(time.RFC3339Nano),
		Action:     action,
		TaskID:     taskID,
		StepID:     stepID,
		DecisionID: decisionID,
		Type:       dtype,
		Choice:     choice,
		Options:    options,
	}
	return al.appendEntry(entry)
}

func (al *AuditLogger) LogConfirmation(action, taskID, stepID, decisionID, choice, argsHash, template, receipt, approver string) error {
	if al == nil || al.filePath == "" {
		return nil
	}
	entry := AuditEntry{
		Timestamp:  time.Now().UTC().Format(time.RFC3339Nano),
		Action:     action,
		TaskID:     taskID,
		StepID:     stepID,
		DecisionID: decisionID,
		Choice:     choice,
		ArgsHash:   argsHash,
		Template:   template,
		Receipt:    receipt,
		Approver:   approver,
	}
	return al.appendEntry(entry)
}

func (al *AuditLogger) appendEntry(entry AuditEntry) error {
	al.mu.Lock()
	defer al.mu.Unlock()
	entry.PrevHash = al.prevHash
	entryCopy := entry
	entryCopy.ThisHash = ""
	canonical, _ := json.Marshal(entryCopy)
	h := sha256.Sum256([]byte(al.prevHash + string(canonical)))
	entry.ThisHash = hex.EncodeToString(h[:])
	al.prevHash = entry.ThisHash

	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	f, err := os.OpenFile(al.filePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(line); err != nil {
		return err
	}
	return nil
}

func splitLastLine(data string) string {
	for i := len(data) - 1; i >= 0; i-- {
		if data[i] == '\n' {
			rest := data[:i]
			for j := len(rest) - 1; j >= 0; j-- {
				if rest[j] == '\n' {
					return rest[j+1:]
				}
			}
			return rest
		}
	}
	return data
}
