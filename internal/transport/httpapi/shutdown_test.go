package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestShutdownWaitsForOrdinaryHandlerAndRejectsLateRequests(t *testing.T) {
	s := &Server{}
	entered, release := make(chan struct{}), make(chan struct{})
	h := s.trackRequests(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	}))
	requestDone := make(chan struct{})
	go func() {
		defer close(requestDone)
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}()
	<-entered
	s.BeginShutdown()
	stopped := make(chan struct{})
	go func() { s.WaitHandlers(); close(stopped) }()
	late := httptest.NewRecorder()
	h.ServeHTTP(late, httptest.NewRequest("GET", "/", nil))
	if late.Code != http.StatusServiceUnavailable {
		t.Errorf("late request = %d", late.Code)
	}
	select {
	case <-stopped:
		t.Error("shutdown returned while an admitted handler still used its dependencies")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("shutdown did not join the completed handler")
	}
	<-requestDone
}
