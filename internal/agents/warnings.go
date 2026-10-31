package agents

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrMissingSessionID reports a transcript whose identity cannot be derived.
// The catalog turns it into an invalid_id warning and keeps scanning.
var ErrMissingSessionID = errors.New("缺少原生会话 ID，未纳入目录")

// WarningKind is the stable, machine-readable category of a non-fatal problem
// found in a native transcript.
//
// Scanning and history share this vocabulary: the catalog, the history reader
// and the web API all classify the same way, so a user sees the same wording
// for the same condition no matter which surface discovered it. The concrete
// strings are part of the API (see the warningDetails field) and must not be
// renamed casually.
type WarningKind string

const (
	// Corrupt marks malformed JSON or a record whose shape cannot be
	// interpreted at all.
	Corrupt WarningKind = "corrupt"
	// Truncated marks a newline-terminated record whose JSON was cut short,
	// typically by a native writer that died mid-append. An unterminated final
	// line is treated as an in-progress write and is intentionally silent.
	Truncated WarningKind = "truncated"
	// Unsupported marks a syntactically valid record, event or content block
	// that this release does not know how to display. It is kept separate from
	// Corrupt so users can tell "newer Agent format" from "broken file".
	Unsupported WarningKind = "unsupported"
	// Oversized marks a single record larger than the read window. It is
	// skipped so paging always makes progress.
	Oversized WarningKind = "oversized"
	// InvalidID marks a transcript whose native session ID is not a UUID. Such
	// a session cannot be resumed or addressed stably, so it is not listed.
	InvalidID WarningKind = "invalid_id"
	// UnsupportedAgent marks a configured native home whose Agent has no
	// adapter in this release.
	UnsupportedAgent WarningKind = "unsupported_agent"
)

// Warning is one non-fatal problem discovered in native data. Detail is the
// stable Chinese message users read; Subject identifies what triggered an
// Unsupported warning (a record type, event type or content block) so
// aggregation can list distinct subjects once instead of repeating the full
// sentence per line. Limit carries the window size for Oversized.
type Warning struct {
	Kind    WarningKind
	Detail  string
	Subject string
	Limit   string
}

func (w Warning) String() string { return w.Detail }

// NewCorruptWarning reports a record that cannot be parsed.
func NewCorruptWarning() Warning {
	return Warning{Kind: Corrupt, Detail: "记录已损坏，无法解析"}
}

// NewTruncatedWarning reports a newline-terminated record whose JSON was cut
// short. An unterminated final line is an in-progress write and stays silent.
func NewTruncatedWarning() Warning {
	return Warning{Kind: Truncated, Detail: "记录被截断，无法解析"}
}

// NewUnsupportedWarning reports a valid construct this release does not know.
// subject is a noun phrase such as `记录类型 "future-event"`.
func NewUnsupportedWarning(subject string) Warning {
	return Warning{
		Kind:    Unsupported,
		Detail:  subject + "暂不支持，已跳过",
		Subject: subject,
	}
}

// NewOversizedWarning reports one record larger than limit.
func NewOversizedWarning(limit string) Warning {
	return Warning{
		Kind:   Oversized,
		Detail: fmt.Sprintf("单条记录超过 %s，已跳过；请在原生 Agent 中查看完整内容", limit),
		Limit:  limit,
	}
}

// NewInvalidIDWarning reports a native session ID that is not a UUID.
func NewInvalidIDWarning(id string) Warning {
	return Warning{
		Kind:   InvalidID,
		Detail: fmt.Sprintf("原生会话 ID %q 不是 UUID，已跳过", id),
	}
}

// NewUnsupportedAgentWarning reports an Agent without an adapter.
func NewUnsupportedAgentWarning(agent string) Warning {
	return Warning{
		Kind:   UnsupportedAgent,
		Detail: fmt.Sprintf("不支持的 Agent %q，已跳过其原生目录", agent),
	}
}

// uuidPattern is the only accepted native session ID shape. Both Codex and
// Claude use UUIDs; anything else cannot be passed to a resume command safely.
var uuidPattern = regexp.MustCompile(
	`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ValidSessionID reports whether id is an acceptable native session ID.
func ValidSessionID(id string) bool { return uuidPattern.MatchString(id) }

// jsonProblemKind separates a torn write from genuinely malformed JSON. The Go
// JSON decoder reports a truncated object as "unexpected end of JSON input";
// any other syntax or shape error is ordinary corruption.
func jsonProblemKind(err error) WarningKind {
	if err != nil && strings.Contains(err.Error(), "unexpected end of JSON input") {
		return Truncated
	}
	return Corrupt
}

// WarningDetail is the machine-readable form exposed through the HTTP API. The
// message mirrors the human-facing warning string.
type WarningDetail struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

// maxWarningSubjects bounds how many distinct unsupported subjects one summary
// lists. The rest are represented by a count, so a file with hundreds of new
// record types still produces one short warning.
const maxWarningSubjects = 5

// warningKindOrder fixes the order summaries appear in, independent of the
// order records were read. Unsupported first matches the long-standing UI.
var warningKindOrder = []WarningKind{
	Unsupported, Corrupt, Truncated, Oversized, InvalidID, UnsupportedAgent,
}

type warningGroup struct {
	first        int
	count        int
	subjects     []string
	seenSubjects map[string]bool
	detail       string
	limit        string
}

// Aggregator collects non-fatal problems while reading one transcript (scan)
// or one history page. Summaries returns one summary per kind with the first
// location and a count, so one broken file never floods the UI.
type Aggregator struct {
	groups map[WarningKind]*warningGroup
}

// NewAggregator creates an empty collector.
func NewAggregator() *Aggregator {
	return &Aggregator{groups: map[WarningKind]*warningGroup{}}
}

// Add records one problem that occurred at a 1-based line or record ordinal.
// at may be 0 for window-level problems such as an oversized record.
func (a *Aggregator) Add(w Warning, at int) {
	if a == nil {
		return
	}
	if a.groups == nil {
		a.groups = map[WarningKind]*warningGroup{}
	}
	group := a.groups[w.Kind]
	if group == nil {
		group = &warningGroup{
			first:        at,
			detail:       w.Detail,
			limit:        w.Limit,
			seenSubjects: map[string]bool{},
		}
		a.groups[w.Kind] = group
	}
	if group.first == 0 && at > 0 {
		group.first = at
	}
	group.count++
	if w.Subject == "" || group.seenSubjects[w.Subject] {
		return
	}
	// Track every distinct subject so repeated ones are not over-counted, but
	// only render the first few to keep the warning short.
	group.seenSubjects[w.Subject] = true
	if len(group.subjects) < maxWarningSubjects {
		group.subjects = append(group.subjects, w.Subject)
	}
}

// Summaries renders one warning per observed kind. location turns the first
// ordinal into a context phrase, for example "第 3 行" while scanning or
// "本页第 3 条记录" while reading history.
func (a *Aggregator) Summaries(location func(int) string) []Warning {
	out := []Warning{}
	if a == nil {
		return out
	}
	for _, kind := range warningKindOrder {
		group := a.groups[kind]
		if group == nil {
			continue
		}
		detail := group.detail
		switch kind {
		case Unsupported:
			detail = fmt.Sprintf("%s起出现暂不支持的内容（%s），已跳过（共 %d 条）",
				location(group.first), summariseSubjects(group), group.count)
		case Corrupt:
			detail = fmt.Sprintf("%s起出现损坏数据，无法解析（共 %d 条），已跳过",
				location(group.first), group.count)
		case Truncated:
			detail = fmt.Sprintf("%s起出现截断的未完成记录，无法解析（共 %d 条），已跳过",
				location(group.first), group.count)
		case Oversized:
			detail = fmt.Sprintf("有 %d 条记录超过 %s，已跳过；请在原生 Agent 中查看完整内容",
				group.count, group.limit)
		default:
			if group.count > 1 {
				detail = fmt.Sprintf("%s（共 %d 条）", group.detail, group.count)
			}
		}
		out = append(out, Warning{Kind: kind, Detail: detail, Subject: group.detail, Limit: group.limit})
	}
	return out
}

func summariseSubjects(group *warningGroup) string {
	joined := strings.Join(group.subjects, "、")
	if len(group.seenSubjects) > len(group.subjects) {
		return fmt.Sprintf("%s 等 %d 种", joined, len(group.seenSubjects))
	}
	return joined
}
