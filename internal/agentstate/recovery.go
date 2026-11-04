package agentstate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Dependency statuses. A dependency is "verified" only when the code path
// that reports it actually checked the claim. Anything that cannot be proven
// from the source home is "partial" (collected, but completeness is unproven)
// or "unavailable" (known to be missing or broken).
const (
	DependencyVerified    = "verified"
	DependencyPartial     = "partial"
	DependencyUnavailable = "unavailable"
)

// Recoverability values. Only DeriveRecovery sets them, and "verified" needs
// a passing native resume plus fully verified history.
const (
	RecoverabilityVerified    = "verified"
	RecoverabilityPartial     = "partial"
	RecoverabilityUnavailable = "unavailable"
)

// ResumeOutcome is the result of one native resume in an isolated home.
// The zero value is ResumeUnproven: no resume was observed.
type ResumeOutcome string

const (
	ResumeUnproven ResumeOutcome = "unproven"
	ResumePassed   ResumeOutcome = "passed"
	ResumeFailed   ResumeOutcome = "failed"
)

// Dependency is one fact the recovered session needs beyond its main file.
type Dependency struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// RecoveryEvidence is everything the rules need. Each field must come from a
// probe or a collection step, never from help text or version output.
type RecoveryEvidence struct {
	// FileReadable means every collected file opened as a regular file.
	FileReadable bool
	Dependencies []Dependency
	Resume       ResumeOutcome
	ResumeDetail string
}

// RecoveryReport separates the three facts the operator needs: the files can
// be read, the history is complete, and native resume worked.
type RecoveryReport struct {
	Readable        bool
	HistoryComplete string // worst dependency status: verified, partial or unavailable
	Resume          ResumeOutcome
	Recoverability  string
	Ready           bool
	Blockers        []string
}

// DeriveRecovery applies the recovery rules. It is pure, so tests can cover
// every combination without touching a home directory.
//
//   - An unreadable file makes the package unavailable.
//   - Ready (and recoverability "verified") requires passed native resume and
//     verified history. Any partial dependency blocks it.
//   - A failed resume, or an unavailable dependency, makes recoverability
//     "unavailable". Everything else short of verified is "partial".
func DeriveRecovery(ev RecoveryEvidence) RecoveryReport {
	resume := ev.Resume
	if resume != ResumePassed && resume != ResumeFailed {
		resume = ResumeUnproven
	}
	report := RecoveryReport{
		Readable: ev.FileReadable,
		Resume:   resume,
	}
	if !ev.FileReadable {
		report.HistoryComplete = DependencyUnavailable
		report.Recoverability = RecoverabilityUnavailable
		report.Blockers = append(report.Blockers, "采集的文件不可读取，无法建立恢复清单")
		return report
	}

	history := DependencyVerified
	for _, dep := range ev.Dependencies {
		switch dep.Status {
		case DependencyVerified:
		case DependencyUnavailable:
			history = DependencyUnavailable
			report.Blockers = append(report.Blockers, fmt.Sprintf("依赖 %s 不可用：%s", dep.Name, dep.Reason))
		default:
			// Partial, or an unrecognized status: never treat it as proven.
			if history != DependencyUnavailable {
				history = DependencyPartial
			}
			report.Blockers = append(report.Blockers, fmt.Sprintf("依赖 %s 未证明完整：%s", dep.Name, dep.Reason))
		}
	}
	report.HistoryComplete = history

	switch resume {
	case ResumeUnproven:
		report.Blockers = append(report.Blockers, "原生 resume 未在隔离 home 中执行，恢复未被证明")
	case ResumeFailed:
		report.Blockers = append(report.Blockers, "原生 resume 失败："+ev.ResumeDetail)
	}

	report.Ready = history == DependencyVerified && resume == ResumePassed
	switch {
	case report.Ready:
		report.Recoverability = RecoverabilityVerified
	case resume == ResumeFailed || history == DependencyUnavailable:
		report.Recoverability = RecoverabilityUnavailable
	default:
		report.Recoverability = RecoverabilityPartial
	}
	return report
}

// RecoveryInspector is optional. An adapter implements it to declare the
// dependencies of a collected package. Adapters without it report one partial
// dependency, because their completeness is unknown.
type RecoveryInspector interface {
	Dependencies(layout Layout, files []SourceFile) []Dependency
}

// ResumeRequest names the isolated home and session for one resume probe.
type ResumeRequest struct {
	Agent     string
	Home      string // must be an isolated home, never the source home
	SessionID string
	CWD       string
}

// ResumeResult is the probe's observation. Detail must be sanitized text.
type ResumeResult struct {
	Outcome ResumeOutcome
	Detail  string
}

// ResumeProbe runs one native resume in an isolated home. Implementations
// must not read credentials and must not touch the source home.
type ResumeProbe interface {
	Resume(ctx context.Context, req ResumeRequest) (ResumeResult, error)
}

// UnprovenResumeProbe is the default. It never starts an Agent, so every
// report it produces stays unproven.
type UnprovenResumeProbe struct{}

func (UnprovenResumeProbe) Resume(context.Context, ResumeRequest) (ResumeResult, error) {
	return ResumeResult{Outcome: ResumeUnproven, Detail: "未执行原生 resume 探针"}, nil
}

var ErrProbeHomeIsSource = errors.New("resume probe home must be isolated from the source home")

// InspectRecovery builds the report for one collected package. It checks file
// readability, asks the adapter for its dependencies and runs the resume probe
// only after the files are readable. The probe home must differ from the
// source home.
func (e *Engine) InspectRecovery(ctx context.Context, agent string, layout Layout, files []SourceFile, probe ResumeProbe, probeHome, cwd string) (RecoveryReport, error) {
	adapter, ok := e.For(agent)
	if !ok {
		return RecoveryReport{}, fmt.Errorf("%w：%s", ErrUnsupportedAgent, agent)
	}
	if probe == nil {
		probe = UnprovenResumeProbe{}
	}
	readable := filesReadable(files)
	var deps []Dependency
	if inspector, ok := adapter.(RecoveryInspector); ok {
		deps = inspector.Dependencies(layout, files)
	} else {
		deps = []Dependency{{Name: "adapter", Status: DependencyPartial, Reason: "适配器未声明依赖"}}
	}
	ev := RecoveryEvidence{FileReadable: readable, Dependencies: deps, Resume: ResumeUnproven}
	if readable && probeHome != "" {
		if sameOrInside(probeHome, layout.Home) {
			return RecoveryReport{}, ErrProbeHomeIsSource
		}
		res, err := probe.Resume(ctx, ResumeRequest{Agent: agent, Home: probeHome, SessionID: layout.SessionID, CWD: cwd})
		if err != nil {
			// A probe that could not run proves nothing about the session.
			ev.Resume = ResumeUnproven
			ev.ResumeDetail = SanitizeProbeText(err.Error())
		} else {
			ev.Resume = res.Outcome
			ev.ResumeDetail = SanitizeProbeText(res.Detail)
		}
	}
	return DeriveRecovery(ev), nil
}

func filesReadable(files []SourceFile) bool {
	if len(files) == 0 {
		return false
	}
	for _, f := range files {
		info, err := os.Lstat(f.NativePath)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func sameOrInside(path, root string) bool {
	if root == "" {
		return false
	}
	p, errP := filepath.Abs(path)
	r, errR := filepath.Abs(root)
	if errP != nil || errR != nil {
		return true
	}
	if strings.EqualFold(p, r) {
		return true
	}
	rel, err := filepath.Rel(r, p)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
