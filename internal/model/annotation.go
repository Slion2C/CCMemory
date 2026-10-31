package model

// Annotation is the user-managed state of one session. It is stored beside the
// data directory and never written back to native Agent records.
type Annotation struct {
	Title    string `json:"title"`
	Favorite bool   `json:"favorite"`
	Hidden   bool   `json:"hidden"`
}
