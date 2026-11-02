package sessions

// ErrUnavailable means the process has no attribute store. The HTTP layer
// answers 503, matching a server started without management attributes.
var ErrUnavailable = errUnavailable{}

type errUnavailable struct{}

func (errUnavailable) Error() string { return "管理属性存储未就绪" }

// ApplyAnnotation overlays a stored attribute onto a native session. The rule
// itself lives on Annotation.ApplyTo so every store shares it.
func ApplyAnnotation(s Session, a Annotation) Session {
	return a.ApplyTo(s)
}
