package routing

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"yardmaster/internal/deploy"
	"yardmaster/internal/fsutil"
)

const historyLimit = 10
const historyNameLayout = "20060102T150405.000000000Z"

type HistoryEntry struct {
	ID        string `json:"id"`
	AppliedAt int64  `json:"applied_at"`
}

func (r *Registry) historyDir() string { return filepath.Join(filepath.Dir(r.file), "history") }

func (r *Registry) History() ([]HistoryEntry, error) {
	files, err := os.ReadDir(r.historyDir())
	out := []HistoryEntry{}
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, file := range slices.Backward(files) {
		id, found := strings.CutSuffix(file.Name(), ".json")
		at, err := time.Parse(historyNameLayout, id)
		if found && err == nil && !file.IsDir() {
			out = append(out, HistoryEntry{ID: id, AppliedAt: at.Unix()})
		}
	}
	return out, nil
}

func (r *Registry) HistoryDeployment(id string) (*deploy.Deployment, error) {
	if _, err := time.Parse(historyNameLayout, id); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(r.historyDir(), id+".json"))
	if err != nil {
		return nil, err
	}
	var entry deploymentState
	err = json.Unmarshal(raw, &entry)
	return entry.Deployment, err
}

func (r *Registry) saveHistory(at time.Time, data []byte) error {
	if err := os.MkdirAll(r.historyDir(), 0o700); err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(r.historyDir(), at.Format(historyNameLayout)+".json"), data, 0o600); err != nil {
		return err
	}
	entries, err := r.History()
	if err != nil {
		return err
	}
	for _, entry := range entries[min(historyLimit, len(entries)):] {
		if err := os.Remove(filepath.Join(r.historyDir(), entry.ID+".json")); err != nil {
			return err
		}
	}
	return nil
}

// AppliedWarning reports a bookkeeping failure after publication.
type AppliedWarning struct{ Err error }

func (e *AppliedWarning) Error() string { return "Deployment applied. Could not save history." }
func (e *AppliedWarning) Unwrap() error { return e.Err }
