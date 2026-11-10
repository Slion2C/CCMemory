package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/runner/livesync"
)

var errDeltaPreparationLimit = errors.New("delta_dependency_preparation_limit")
var errDeltaNeedsDependencyOnly = errors.New("delta_dependency_needs_own_preparation_budget")
var errDeltaPending = errors.New("delta task is pending; replay it unchanged before planning")

type preparedDeltaDependency struct {
	ref    livesync.DependencyRef
	object livesync.DependencyObject
}

// prepareDeltaDependencies performs no network work. It freezes a stable,
// bounded prefix of the current closure; another task handles the remainder.
func (l *LiveSync) prepareDeltaDependencies(ctx context.Context, updates []depCandidate, rawAllowance, sanitizedAllowance int64) ([]preparedDeltaDependency, bool, error) {
	ordered := append([]depCandidate(nil), updates...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].ref.Logical < ordered[j].ref.Logical })
	if rawAllowance < 0 || sanitizedAllowance < 0 {
		return nil, false, errDeltaPreparationLimit
	}
	var rawPrepared, sanitizedPrepared int64
	out := make([]preparedDeltaDependency, 0, min(len(ordered), livesync.MaxTaskDependencies))
	for _, candidate := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if len(out) == livesync.MaxTaskDependencies {
			return out, true, nil
		}
		if candidate.ref.Size < 0 || candidate.ref.Size > livesync.MaxPreparedRawBytes {
			return nil, false, errDeltaPreparationLimit
		}
		if candidate.ref.Size > rawAllowance-rawPrepared {
			if len(out) != 0 {
				return out, true, nil
			}
			return nil, false, errDeltaNeedsDependencyOnly
		}
		raw, err := readDeltaDependency(ctx, candidate)
		if err != nil {
			return nil, false, err
		}
		sanitized := livesync.SanitizeScope(raw)
		if int64(len(sanitized)) > sanitizedAllowance-sanitizedPrepared {
			if len(out) != 0 {
				return out, true, nil
			}
			if sanitizedAllowance < livesync.MaxPreparedSanitizedBytes {
				return nil, false, errDeltaNeedsDependencyOnly
			}
			return nil, false, errDeltaPreparationLimit
		}
		ref := candidate.ref
		sum := sha256.Sum256(sanitized)
		ref.SHA256, ref.Size = hex.EncodeToString(sum[:]), int64(len(sanitized))
		object, err := livesync.StageDeltaDependency(ctx, filepath.Join(l.dir, "deltas"), ref, sanitized)
		if err != nil {
			return nil, false, err
		}
		out = append(out, preparedDeltaDependency{ref: ref, object: object})
		rawPrepared += candidate.ref.Size
		sanitizedPrepared += ref.Size
	}
	return out, false, nil
}

func readDeltaDependency(ctx context.Context, candidate depCandidate) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	info, err := os.Lstat(candidate.path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != candidate.ref.Size {
		return nil, fmt.Errorf("依赖文件在读取前已改变：%s", candidate.ref.Logical)
	}
	f, err := os.Open(candidate.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// A source growing after Collect cannot turn preparation into an unbounded
	// ReadFile. The digest is checked against the original native plan afterward.
	raw, err := io.ReadAll(io.LimitReader(safefs.NewContextReader(ctx, f), candidate.ref.Size+1))
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	if int64(len(raw)) != candidate.ref.Size || hex.EncodeToString(sum[:]) != candidate.ref.RawSHA256 {
		return nil, fmt.Errorf("依赖文件在读取时已改变：%s", candidate.ref.Logical)
	}
	return raw, nil
}
