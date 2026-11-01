package hub

import (
	"agentrepo/internal/model"
	"agentrepo/internal/repository/legacyjson"
	"agentrepo/internal/repository/local"
)

// Legacy adapts the M1.0 in-memory catalog and metadata.json store to Directory.
// Production local mode does not use it; existing tests do, so the HTTP
// handlers have one call path either way.
type Legacy struct {
	Catalog  *local.Catalog
	Metadata *legacyjson.Metadata
}

// List returns the cached catalog with attributes applied. metadataError is
// the Chinese warning the UI already renders, or empty when the file is healthy.
func (d Legacy) List() ([]model.Session, string, error) {
	if d.Catalog == nil {
		return []model.Session{}, "", nil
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
func (d Legacy) Refresh() ([]string, []model.WarningDetail, error) {
	if d.Catalog == nil {
		return nil, nil, errNoCatalog
	}
	_, warnings := d.Catalog.Refresh()
	return warnings, d.Catalog.WarningDetails(), nil
}

// Get returns the native session without applying attributes. History and
// terminal launch need the file path, not the display name.
func (d Legacy) Get(key string) (model.Session, bool, error) {
	if d.Catalog == nil {
		return model.Session{}, false, nil
	}
	s, ok := d.Catalog.Get(key)
	return s, ok, nil
}

// History reads one transcript page through the native readers. It reports
// whether the session exists before any file is opened.
func (d Legacy) History(key string, before int64) (model.History, bool, error) {
	item, ok, err := d.Get(key)
	if err != nil || !ok {
		return model.History{}, ok, err
	}
	history, err := local.ReadHistory(item, before)
	return history, true, err
}

// Roots returns the configured native homes.
func (d Legacy) Roots() []model.Root {
	if d.Catalog == nil {
		return nil
	}
	return d.Catalog.Roots
}

// Annotation returns the stored override. A missing metadata store is unavailable.
func (d Legacy) Annotation(key string) (model.Annotation, error) {
	if d.Metadata == nil {
		return model.Annotation{}, ErrUnavailable
	}
	return d.Metadata.Get(key), nil
}

// SetAnnotation writes one override through the JSON store.
func (d Legacy) SetAnnotation(key string, a model.Annotation) error {
	if d.Metadata == nil {
		return ErrUnavailable
	}
	return d.Metadata.Set(key, a)
}

// Apply overlays the stored override onto s.
func (d Legacy) Apply(s model.Session) (model.Session, error) {
	if d.Metadata == nil {
		return s, nil
	}
	return d.Metadata.Apply(s), nil
}

var (
	_            Directory = Legacy{}
	errNoCatalog           = errCatalog{}
)

type errCatalog struct{}

func (errCatalog) Error() string { return "目录未配置" }
