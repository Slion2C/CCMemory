package legacyjson

import (
	"agentrepo/internal/sessions"
	sessionfs "agentrepo/internal/storage/sessionfs"
)

// Legacy adapts the M1.0 in-memory catalog and metadata.json store to the HTTP catalog port.
// Production local mode does not use it; existing tests do, so the HTTP
// handlers have one call path either way.
type Legacy struct {
	Adapters []sessions.TranscriptAdapter
	Catalog  *sessionfs.Catalog
	Metadata *Metadata
}

// List returns the cached catalog with attributes applied. metadataError is
// the Chinese warning the UI already renders, or empty when the file is healthy.
func (d Legacy) List() ([]sessions.Session, string, error) {
	if d.Catalog == nil {
		return []sessions.Session{}, "", nil
	}
	items := d.Catalog.List()
	if d.Metadata == nil {
		return items, "", nil
	}
	problem := d.Metadata.Problem()
	items = d.Metadata.ApplyAll(items)
	if problem != nil {
		return items, problem.Error(), nil
	}
	return items, "", nil
}

// Refresh rescans native homes. The scan stays read-only inside the catalog.
func (d Legacy) Refresh() ([]string, []sessions.WarningDetail, error) {
	if d.Catalog == nil {
		return nil, nil, errNoCatalog
	}
	_, warnings := d.Catalog.Refresh()
	return warnings, d.Catalog.WarningDetails(), nil
}

// Get returns the native session without applying attributes. sessions.History and
// terminal launch need the file path, not the display name.
func (d Legacy) Get(key string) (sessions.Session, bool, error) {
	if d.Catalog == nil {
		return sessions.Session{}, false, nil
	}
	s, ok := d.Catalog.Get(key)
	return s, ok, nil
}

// sessions.History reads one transcript page through the native readers. It reports
// whether the session exists before any file is opened.
func (d Legacy) History(key string, before int64) (sessions.History, bool, error) {
	item, ok, err := d.Get(key)
	if err != nil || !ok {
		return sessions.History{}, ok, err
	}
	history, err := sessionfs.ReadHistory(item, before, d.Adapters...)
	return history, true, err
}

// Roots returns the configured native homes.
func (d Legacy) Roots() []sessions.Root {
	if d.Catalog == nil {
		return nil
	}
	return d.Catalog.Roots
}

// sessions.Annotation returns the stored override. A missing metadata store is unavailable.
func (d Legacy) Annotation(key string) (sessions.Annotation, error) {
	if d.Metadata == nil {
		return sessions.Annotation{}, sessions.ErrUnavailable
	}
	return d.Metadata.Get(key), nil
}

// SetAnnotation writes one override through the JSON store.
func (d Legacy) SetAnnotation(key string, a sessions.Annotation) error {
	if d.Metadata == nil {
		return sessions.ErrUnavailable
	}
	return d.Metadata.Set(key, a)
}

// Apply overlays the stored override onto s.
func (d Legacy) Apply(s sessions.Session) (sessions.Session, error) {
	if d.Metadata == nil {
		return s, nil
	}
	return d.Metadata.Apply(s), nil
}

var errNoCatalog = errCatalog{}

type errCatalog struct{}

func (errCatalog) Error() string { return "目录未配置" }
