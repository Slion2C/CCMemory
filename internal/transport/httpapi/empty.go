package httpapi

import (
	sessions "agentrepo/internal/sessions"
)

type emptyDirectory struct{}

func (emptyDirectory) List() ([]sessions.Session, string, error) {
	return []sessions.Session{}, "", nil
}

func (emptyDirectory) Refresh() ([]string, []sessions.WarningDetail, error) {
	return nil, nil, sessions.ErrUnavailable
}

func (emptyDirectory) Get(string) (sessions.Session, bool, error) {
	return sessions.Session{}, false, nil
}

func (emptyDirectory) History(string, int64) (sessions.History, bool, error) {
	return sessions.History{}, false, nil
}

func (emptyDirectory) Roots() []sessions.Root { return nil }

func (emptyDirectory) Annotation(string) (sessions.Annotation, error) {
	return sessions.Annotation{}, sessions.ErrUnavailable
}

func (emptyDirectory) SetAnnotation(string, sessions.Annotation) error {
	return sessions.ErrUnavailable
}

func (emptyDirectory) Apply(s sessions.Session) (sessions.Session, error) { return s, nil }
