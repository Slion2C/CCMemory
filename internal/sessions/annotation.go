package sessions

// Annotation is the user-managed state of one session. It is stored beside the
// data directory and never written back to native Agent records.
type Annotation struct {
	Title    string `json:"title"`
	Favorite bool   `json:"favorite"`
	Hidden   bool   `json:"hidden"`
}

// ApplyTo overlays the stored attribute onto s. A blank stored title never
// replaces the native title, because clearing a custom title is how a user
// returns the session to its native name. The flags are always taken from the
// stored value.
func (a Annotation) ApplyTo(s Session) Session {
	if a.Title != "" {
		s.Title = a.Title
	}
	s.Favorite = a.Favorite
	s.Hidden = a.Hidden
	return s
}
