// Package handoffengine orchestrates the device side of a cross-agent
// handoff: preflight both endpoints, stop the source, cut a local native
// snapshot and report each stage to the Hub. It owns no storage, transport or
// Agent implementation; every capability arrives through a consumer-side port.
package handoffengine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"agentrepo/internal/handoff"
)

// ErrNotReady means the Runner lifecycle has not bound its stop capability
// yet. It is transient: the next poll retries without touching the handoff.
var ErrNotReady = errors.New("交接停止能力尚未就绪")

var (
	// ErrTargetUnavailable means the target Agent or device cannot be used at
	// creation time. It maps to target_unavailable.
	ErrTargetUnavailable = errors.New("目标设备或 Agent 在创建时不可用")
	// ErrTargetBindFailed means a native session exists but could not be read
	// or bound. It must never cause a second native session to be created.
	ErrTargetBindFailed = errors.New("目标原生会话已创建但无法绑定")
	// ErrSummarizeTimeout marks a summary run that hit its deadline.
	ErrSummarizeTimeout = errors.New("摘要运行超时")
	// ErrSummarizeEmpty marks a summary run that produced no output.
	ErrSummarizeEmpty = errors.New("摘要运行没有输出")
	// ErrSummarizeOutputLimit marks output above the platform cap.
	ErrSummarizeOutputLimit = errors.New("摘要输出超过上限")
	// ErrSummarizeInvalid marks output that is not a valid six-section summary.
	// It wraps handoff.ErrSummaryInvalid when the structure is wrong.
	ErrSummarizeInvalid = handoff.ErrSummaryInvalid
)

// TargetCreateError is a target creation failure that carries the native
// identity and proof the Hub needs to choose a safe retry path. Proof
// thread_exists reuses this thread; not_started permits a new creation;
// unknown keeps the handoff locked. It never imports an Agent package.
type TargetCreateError struct {
	Proof      handoff.TargetCreateProof
	ThreadID   string
	NativePath string
	Err        error
}

func (e *TargetCreateError) Error() string {
	if e.ThreadID != "" {
		return fmt.Sprintf("目标会话创建失败（线程 %s）：%v", e.ThreadID, e.Err)
	}
	return fmt.Sprintf("目标会话创建失败：%v", e.Err)
}

func (e *TargetCreateError) Unwrap() error { return e.Err }

// Task is one handoff this device must advance.
type Task struct {
	Handoff handoff.Record
	Roles   []handoff.Role
}

// TaskSource lists this device's assigned handoff work.
type TaskSource interface {
	Assigned(ctx context.Context) ([]Task, error)
}

// PreflightOutcome is one endpoint's verification result.
type PreflightOutcome struct {
	Passed  bool
	Message string
	RepoKey string
	Commit  string
}

// Preflighter verifies the local side of a handoff. Source and target are
// separate because they take different measurements: the source provides the
// repository and commit, and the target must match them.
type Preflighter interface {
	PreflightSource(ctx context.Context, task Task) (PreflightOutcome, error)
	PreflightTarget(ctx context.Context, task Task) (PreflightOutcome, error)
}

// SourceSession identifies the native session the snapshot must cover.
type SourceSession struct {
	Agent     string
	ID        string
	NativeKey string
	CWD       string
	Home      string
	File      string
}

// StopResult is the proven stop plus the native identity needed to cut it.
type StopResult struct {
	Evidence handoff.StopEvidence
	Session  SourceSession
	CopyID   string
}

// Stopper reuses the existing same-agent stop path. It must return evidence
// only after the process tree is proven ended and the Hub accepted the final
// history head.
type Stopper interface {
	Stop(ctx context.Context, task Task) (StopResult, error)
}

// Snapshotter writes the native snapshot to a local directory and returns only
// its metadata. It never uploads to the content-addressed store.
type Snapshotter interface {
	Snapshot(ctx context.Context, task Task, stopped StopResult) (handoff.SourceCut, error)
}

// Summarizer runs the source Agent against the fixed cut and returns validated,
// redacted summary metadata after uploading the body to the Hub CAS.
type Summarizer interface {
	Summarize(ctx context.Context, task Task) (handoff.Summary, error)
}

// TargetCreation is one created or resumed target session. Lines and Head are
// the redacted platform history the Hub imports into the target lineage.
type TargetCreation struct {
	ThreadID           string
	NativeKey          string
	NativePath         string
	HomeID             string
	FileInstanceID     string
	CWD                string
	InjectedMessage    string
	Lines              []string
	Head               handoff.HistoryHead
	FirstTurnCompleted bool
	TurnStatus         string
	Recovered          bool
}

// TargetCreator creates the Codex session for a confirmed handoff. It is
// implemented by app with the Codex app-server and transcript adapter; the
// engine owns no Agent or lineage code. When the handoff already recorded a
// thread, the implementation must read that native session instead of creating
// a second one.
type TargetCreator interface {
	CreateTarget(ctx context.Context, task Task) (TargetCreation, error)
}

// Reporter sends stage results to the Hub and returns the resulting record.
// The returned record lets the engine see whether both preflights passed
// without a second read.
type Reporter interface {
	ReportPreflight(ctx context.Context, task Task, report handoff.PreflightReport) (handoff.Record, error)
	ReportStop(ctx context.Context, task Task, report handoff.StopReport) (handoff.Record, error)
	ReportSummary(ctx context.Context, task Task, report handoff.SummaryReport) (handoff.Record, error)
	ReportTarget(ctx context.Context, task Task, report handoff.TargetReport) (handoff.Record, error)
}

// Options are the injected capabilities and polling settings.
type Options struct {
	Tasks     TaskSource
	Preflight Preflighter
	Stop      Stopper
	Snapshot  Snapshotter
	Summarize Summarizer
	Target    TargetCreator
	Report    Reporter
	Interval  time.Duration
	Logf      func(format string, args ...any)
}

// Engine polls assigned handoffs and advances each device role exactly one
// stage per pass.
type Engine struct {
	tasks     TaskSource
	preflight Preflighter
	stop      Stopper
	snapshot  Snapshotter
	summarize Summarizer
	target    TargetCreator
	report    Reporter
	interval  time.Duration
	logf      func(format string, args ...any)
}

// New binds the engine to its ports.
func New(opts Options) *Engine {
	interval := opts.Interval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	logf := opts.Logf
	if logf == nil {
		logf = log.Printf
	}
	return &Engine{
		tasks:     opts.Tasks,
		preflight: opts.Preflight,
		stop:      opts.Stop,
		snapshot:  opts.Snapshot,
		summarize: opts.Summarize,
		target:    opts.Target,
		report:    opts.Report,
		interval:  interval,
		logf:      logf,
	}
}

// Run polls until the context ends. A pass failure is logged and retried on
// the next tick; handoff state on the Hub remains the authority.
func (e *Engine) Run(ctx context.Context) error {
	if e.tasks == nil || e.report == nil {
		return errors.New("交接引擎缺少任务源或上报端口")
	}
	ticker := time.NewTicker(e.interval)
	defer ticker.Stop()
	for {
		if err := e.Poll(ctx); err != nil && ctx.Err() == nil {
			e.logf("交接任务推进失败：%v", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Poll processes every task once and joins per-task errors.
func (e *Engine) Poll(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return nil
	}
	tasks, err := e.tasks.Assigned(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, task := range tasks {
		if err := e.Process(ctx, task); err != nil {
			errs = append(errs, fmt.Errorf("交接 %s：%w", task.Handoff.ID, err))
		}
	}
	return errors.Join(errs...)
}

// Process advances one task through the stages this device is responsible for.
// Work is strictly ordered: the source preflight provides the repository and
// commit the target preflight compares against, and stopping is impossible
// until both sides passed.
func (e *Engine) Process(ctx context.Context, task Task) error {
	record := task.Handoff
	if !record.Status.Active() {
		return nil
	}
	sourceRole := handoff.HasRole(task.Roles, handoff.RoleSource)
	targetRole := handoff.HasRole(task.Roles, handoff.RoleTarget)

	if sourceRole {
		switch record.Status {
		case handoff.StatusRequested, handoff.StatusPreflighting:
			if record.SourcePreflight == handoff.PreflightPending {
				next, err := e.reportSourcePreflight(ctx, task)
				if err != nil {
					return err
				}
				record = next
				task.Handoff = next
			}
		}
	}

	if targetRole && record.Status == handoff.StatusPreflighting &&
		record.SourcePreflight == handoff.PreflightPassed &&
		record.TargetPreflight == handoff.PreflightPending {
		next, err := e.reportTargetPreflight(ctx, task)
		if err != nil {
			return err
		}
		record = next
		task.Handoff = next
	}

	if sourceRole && record.Status == handoff.StatusStopping {
		return e.stopSource(ctx, task)
	}
	if sourceRole && record.Status == handoff.StatusSummarizing {
		return e.summarizeSource(ctx, task)
	}
	if targetRole && record.Status == handoff.StatusTargetCreating {
		return e.createTarget(ctx, task)
	}
	return nil
}

// createTarget creates or resumes the target native session and reports its
// identity and first history. A creation failure is durable on the Hub; a
// report transport error stays transient so the next poll retries the same
// already-created thread.
func (e *Engine) createTarget(ctx context.Context, task Task) error {
	if e.target == nil {
		return errors.New("交接引擎缺少目标创建端口")
	}
	creation, err := e.target.CreateTarget(ctx, task)
	if err != nil {
		if errors.Is(err, ErrNotReady) {
			return nil
		}
		return e.reportTargetFailure(ctx, task, targetFailureCode(err), err)
	}
	report := handoff.TargetReport{
		Role:               handoff.RoleTarget,
		Passed:             true,
		ThreadID:           creation.ThreadID,
		NativeKey:          creation.NativeKey,
		NativePath:         creation.NativePath,
		HomeID:             creation.HomeID,
		FileInstanceID:     creation.FileInstanceID,
		CWD:                creation.CWD,
		InjectedMessage:    creation.InjectedMessage,
		Lines:              creation.Lines,
		Head:               creation.Head,
		FirstTurnCompleted: creation.FirstTurnCompleted,
		TurnStatus:         creation.TurnStatus,
		Recovered:          creation.Recovered,
	}
	if err := report.Validate(); err != nil {
		return e.reportTargetFailure(ctx, task, handoff.FailureTargetCreateFailed, err)
	}
	_, err = e.report.ReportTarget(ctx, task, report)
	return err
}

func (e *Engine) reportTargetFailure(ctx context.Context, task Task, code handoff.FailureCode, cause error) error {
	message := strings.TrimSpace(cause.Error())
	if len(message) > 1024 {
		message = message[:1024]
	}
	report := handoff.TargetReport{
		Role:        handoff.RoleTarget,
		Passed:      false,
		FailureCode: code,
		Message:     message,
	}
	var createErr *TargetCreateError
	if errors.As(cause, &createErr) {
		report.ThreadID = createErr.ThreadID
		report.NativePath = createErr.NativePath
		report.CreateProof = createErr.Proof
	}
	if code == handoff.FailureTargetBindFailed && report.ThreadID == "" {
		report.ThreadID = task.Handoff.TargetThreadID
	}
	// A failure without device evidence must never look like a safe retry.
	switch {
	case code == handoff.FailureTargetBindFailed && report.ThreadID != "":
		report.CreateProof = handoff.TargetCreateProofThreadExists
	case code == handoff.FailureTargetBindFailed:
		// No native identity means the session cannot be reused; record the
		// locked creation state instead of pretending a thread exists.
		report.FailureCode = handoff.FailureTargetCreateFailed
		report.CreateProof = handoff.TargetCreateProofUnknown
	case report.CreateProof == "" && code == handoff.FailureTargetUnavailable:
		report.CreateProof = handoff.TargetCreateProofNotStarted
	case report.CreateProof == "":
		report.CreateProof = handoff.TargetCreateProofUnknown
	}
	_, reportErr := e.report.ReportTarget(ctx, task, report)
	if reportErr != nil {
		return errors.Join(cause, reportErr)
	}
	return nil
}

// targetFailureCode maps target-side sentinels onto the fixed failure codes.
// Any other creation error is target_create_failed.
func targetFailureCode(err error) handoff.FailureCode {
	switch {
	case errors.Is(err, ErrTargetUnavailable):
		return handoff.FailureTargetUnavailable
	case errors.Is(err, ErrTargetBindFailed):
		return handoff.FailureTargetBindFailed
	default:
		return handoff.FailureTargetCreateFailed
	}
}

func (e *Engine) reportSourcePreflight(ctx context.Context, task Task) (handoff.Record, error) {
	outcome, err := e.preflight.PreflightSource(ctx, task)
	report := handoff.PreflightReport{
		Role:    handoff.RoleSource,
		Passed:  outcome.Passed && err == nil,
		Message: outcome.Message,
		RepoKey: outcome.RepoKey,
		Commit:  outcome.Commit,
	}
	if err != nil {
		report.Message = err.Error()
	}
	return e.report.ReportPreflight(ctx, task, report)
}

func (e *Engine) reportTargetPreflight(ctx context.Context, task Task) (handoff.Record, error) {
	outcome, err := e.preflight.PreflightTarget(ctx, task)
	report := handoff.PreflightReport{
		Role:    handoff.RoleTarget,
		Passed:  outcome.Passed && err == nil,
		Message: outcome.Message,
	}
	if err != nil {
		report.Message = err.Error()
	}
	return e.report.ReportPreflight(ctx, task, report)
}

// stopSource reports a stop failure instead of returning it whenever the
// device could not prove the stop or finish the local cut. The source stays
// exactly where the failed attempt left it.
func (e *Engine) stopSource(ctx context.Context, task Task) error {
	stopped, stopErr := e.stop.Stop(ctx, task)
	if errors.Is(stopErr, ErrNotReady) {
		// The runner is still starting. Nothing happened, so the handoff must
		// not be failed for it.
		return nil
	}
	if stopErr != nil {
		return e.reportStopFailure(ctx, task, stopErr)
	}
	if !stopped.Evidence.Valid() {
		return e.reportStopFailure(ctx, task, errors.New("停止证明不完整，无法证明源进程树已结束"))
	}
	cut, err := e.snapshot.Snapshot(ctx, task, stopped)
	if err != nil {
		return e.reportStopFailure(ctx, task, fmt.Errorf("本地原生快照失败：%w", err))
	}
	if !cut.Valid() {
		return e.reportStopFailure(ctx, task, errors.New("本地原生快照缺少切点标识或 adapter 版本"))
	}
	if strings.TrimSpace(cut.SourceHead) != stopped.Evidence.FinalHistoryHead {
		return e.reportStopFailure(ctx, task, errors.New("快照切点与停止证明的最终历史不一致"))
	}
	_, err = e.report.ReportStop(ctx, task, handoff.StopReport{
		Role:     handoff.RoleSource,
		Passed:   true,
		Evidence: stopped.Evidence,
		Cut:      cut,
	})
	return err
}

func (e *Engine) reportStopFailure(ctx context.Context, task Task, cause error) error {
	message := strings.TrimSpace(cause.Error())
	if len(message) > 1024 {
		message = message[:1024]
	}
	_, reportErr := e.report.ReportStop(ctx, task, handoff.StopReport{
		Role:    handoff.RoleSource,
		Passed:  false,
		Message: message,
	})
	if reportErr != nil {
		return errors.Join(cause, reportErr)
	}
	// The failure is now durable on the Hub. Reporting it is the successful
	// outcome of this pass; the next retry follows the Hub's retry policy.
	return nil
}

// summarizeSource runs the source Agent at the fixed cut and reports either the
// validated metadata or one of the two summary failure codes. Errors that do
// not map to a fixed code stay transient: the handoff keeps its status and the
// next poll retries without inventing a failure.
func (e *Engine) summarizeSource(ctx context.Context, task Task) error {
	if e.summarize == nil {
		return errors.New("交接引擎缺少摘要端口")
	}
	summary, err := e.summarize.Summarize(ctx, task)
	if err != nil {
		code := summarizeFailureCode(err)
		if code == "" {
			return err
		}
		return e.reportSummaryFailure(ctx, task, code, err)
	}
	if !summary.Valid() {
		return e.reportSummaryFailure(ctx, task, handoff.FailureSummarizeInvalid,
			fmt.Errorf("%w：摘要元数据不完整", handoff.ErrSummaryInvalid))
	}
	_, err = e.report.ReportSummary(ctx, task, handoff.SummaryReport{
		Role:    handoff.RoleSource,
		Passed:  true,
		Summary: summary,
	})
	return err
}

func (e *Engine) reportSummaryFailure(ctx context.Context, task Task, code handoff.FailureCode, cause error) error {
	message := strings.TrimSpace(cause.Error())
	if len(message) > 1024 {
		message = message[:1024]
	}
	_, reportErr := e.report.ReportSummary(ctx, task, handoff.SummaryReport{
		Role:        handoff.RoleSource,
		Passed:      false,
		FailureCode: code,
		Message:     message,
	})
	if reportErr != nil {
		return errors.Join(cause, reportErr)
	}
	// The failure is durable on the Hub; the next retry follows its policy.
	return nil
}

// summarizeFailureCode maps the documented summary failures onto fixed codes.
// Any other error is transient and must not fail the handoff.
func summarizeFailureCode(err error) handoff.FailureCode {
	switch {
	case errors.Is(err, ErrSummarizeTimeout), errors.Is(err, context.DeadlineExceeded):
		return handoff.FailureSummarizeTimeout
	case errors.Is(err, ErrSummarizeEmpty), errors.Is(err, ErrSummarizeOutputLimit),
		errors.Is(err, handoff.ErrSummaryInvalid):
		return handoff.FailureSummarizeInvalid
	default:
		return ""
	}
}
