package hub

import (
	"agentrepo/internal/model"
)

// ErrUnavailable means the process has no attribute store. The HTTP layer
// answers 503, matching a server started without management attributes.
var ErrUnavailable = errUnavailable{}

type errUnavailable struct{}

func (errUnavailable) Error() string { return "管理属性存储未就绪" }

// Directory is the single Hub surface for the session catalog and its
// management attributes. local mode and hub mode both implement it; the HTTP
// server does not keep a second copy of that logic.
//
// Repository grants are applied with CanAccessRepo, FilterSessions and Decide
// after a Directory read. The catalog and the SQLite snapshot share that
// check, so a missing session and an out-of-scope session can return the
// same denial.
type Directory interface {
	List() ([]model.Session, string, error)
	Refresh() ([]string, []model.WarningDetail, error)
	Get(key string) (model.Session, bool, error)
	History(key string, before int64) (model.History, bool, error)
	Roots() []model.Root
	Annotation(key string) (model.Annotation, error)
	SetAnnotation(key string, a model.Annotation) error
	Apply(s model.Session) (model.Session, error)
}

// ApplyAnnotation overlays a stored attribute onto a native session. The rule
// itself lives on model.Annotation.ApplyTo so every store shares it.
func ApplyAnnotation(s model.Session, a model.Annotation) model.Session {
	return a.ApplyTo(s)
}
