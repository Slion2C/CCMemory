package handoffadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/handoff"
	"agentrepo/internal/platform/atomicfile"
)

// Cut is the on-disk metadata of one local source snapshot. The JSON keys are
// the existing artifact format; readers keep accepting records that predate
// some fields.
type Cut struct {
	HandoffID       string `json:"handoffId"`
	CutID           string `json:"cutId"`
	SourceHead      string `json:"sourceHead,omitempty"`
	SourceAdapter   string `json:"sourceAdapter,omitempty"`
	SourceAgent     string `json:"sourceAgent,omitempty"`
	NativeSessionID string `json:"nativeSessionId,omitempty"`
	ManifestBytes   int    `json:"manifestBytes,omitempty"`
	ManifestSHA256  string `json:"manifestSHA256,omitempty"`
	SourceDeviceID  string `json:"sourceDeviceId,omitempty"`
	SourceCopyID    string `json:"sourceCopyId,omitempty"`

	// Dir is the resolved snapshot directory. It is never written to cut.json.
	Dir string `json:"-"`
}

// CutStore owns the local snapshot directory layout and cut.json schema.
type CutStore struct {
	DataDir string
}

// Dir returns the snapshot directory for one handoff attempt.
func (s CutStore) Dir(handoffID string, attempt int) string {
	return filepath.Join(s.DataDir, "handoff-cuts", SafeName(handoffID)+"-"+strconv.Itoa(attempt))
}

// Write records one cut in an already staged directory.
func (s CutStore) Write(dir string, cut Cut) error {
	raw, err := json.MarshalIndent(cut, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("无法创建本地切点目录：%w", err)
	}
	if err := atomicfile.Write(filepath.Join(dir, "cut.json"), raw); err != nil {
		return fmt.Errorf("无法写入本地切点清单：%w", err)
	}
	return nil
}

// Find locates the earliest local snapshot carrying cutID for this handoff.
// Regeneration reuses that directory even after the attempt counter advances.
func (s CutStore) Find(handoffID, cutID string) (Cut, error) {
	root := filepath.Join(s.DataDir, "handoff-cuts")
	entries, err := os.ReadDir(root)
	if err != nil {
		return Cut{}, fmt.Errorf("无法读取本地切点目录：%w", err)
	}
	prefix := SafeName(handoffID) + "-"
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "cut.json"))
		if err != nil {
			continue
		}
		var cut Cut
		if json.Unmarshal(raw, &cut) != nil || cut.CutID != cutID {
			continue
		}
		if cut.HandoffID != "" && cut.HandoffID != handoffID {
			continue
		}
		cut.Dir = dir
		return cut, nil
	}
	return Cut{}, fmt.Errorf("找不到源码切点 %s 的本地快照", cutID)
}

// Read locates and validates the cut manifest against the record digest.
func (s CutStore) Read(engine *agentstate.Engine, record handoff.Record) (Cut, agentstate.Manifest, error) {
	if strings.TrimSpace(record.CutID) == "" {
		return Cut{}, agentstate.Manifest{}, fmt.Errorf("%w：交接缺少源码切点", handoff.ErrSummaryInvalid)
	}
	cut, err := s.Find(record.ID, record.CutID)
	if err != nil {
		return Cut{}, agentstate.Manifest{}, err
	}
	manifestPath := filepath.Join(cut.Dir, "manifest.json")
	digest, err := agentstate.HashFile(manifestPath)
	if err != nil {
		return Cut{}, agentstate.Manifest{}, fmt.Errorf("无法读取本地切点清单：%w", err)
	}
	if digest != record.CutID {
		return Cut{}, agentstate.Manifest{}, fmt.Errorf("本地切点清单与交接记录不一致：%s", digest)
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return Cut{}, agentstate.Manifest{}, fmt.Errorf("无法读取本地切点清单：%w", err)
	}
	manifest, err := engine.ReadManifest(raw)
	if err != nil {
		return Cut{}, agentstate.Manifest{}, fmt.Errorf("本地切点清单无效：%w", err)
	}
	return cut, manifest, nil
}

// Cleanup removes local snapshots whose handoff reached a terminal state. A
// retryable failure keeps its cut because the retry reuses the same source
// cut; summary_ready never expires and always keeps it.
func (s CutStore) Cleanup(ctx context.Context, lookup func(context.Context, string) (handoff.Record, error)) error {
	root := filepath.Join(s.DataDir, "handoff-cuts")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("无法读取本地交接切点：%w", err)
	}
	states := map[string]cutDisposition{}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		dir := filepath.Join(root, name)
		if strings.HasPrefix(name, ".cut-") {
			// A crash can leave an unrenamed temporary snapshot. It never
			// belongs to a handoff record.
			if err := os.RemoveAll(dir); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, "cut.json"))
		if err != nil {
			continue
		}
		var cut Cut
		if json.Unmarshal(raw, &cut) != nil || cut.HandoffID == "" {
			continue
		}
		cached, ok := states[cut.HandoffID]
		if !ok {
			cached = cutDispositionFor(ctx, cut.HandoffID, lookup)
			states[cut.HandoffID] = cached
		}
		if cached != cutRemove {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// cutDisposition is the explicit cleanup decision for one local cut.
type cutDisposition uint8

const (
	// cutUnknown means the lookup failed transiently: keep the cut and retry on
	// the next poll.
	cutUnknown cutDisposition = iota
	// cutKeep means the handoff can still use this cut.
	cutKeep
	// cutRemove means the handoff reached a terminal state or no longer exists.
	cutRemove
)

func cutDispositionFor(ctx context.Context, id string, lookup func(context.Context, string) (handoff.Record, error)) cutDisposition {
	record, err := lookup(ctx, id)
	if errors.Is(err, handoff.ErrNotFound) {
		return cutRemove
	}
	if err != nil {
		return cutUnknown
	}
	switch record.Status {
	case handoff.StatusReady, handoff.StatusCancelled:
		return cutRemove
	case handoff.StatusFailed:
		if _, _, planErr := handoff.RetryPlan(record); errors.Is(planErr, handoff.ErrNotRetryable) {
			return cutRemove
		}
		return cutKeep
	default:
		return cutKeep
	}
}
