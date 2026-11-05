package httpapi

import (
	"io"
	"net/http"
)

type diagnosticCountingBody struct {
	io.ReadCloser
	bytes int
}

func (c *diagnosticCountingBody) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.bytes += n
	return n, err
}

func (s *Server) protocolLiveStatus(w http.ResponseWriter, r *http.Request) {
	if s.Protocol == nil {
		fail(w, 404, "protocol_not_found")
		return
	}
	view, err := s.Protocol.LiveStatus(r.Context(), protocolCaller(r), r.PathValue("id"))
	if err != nil {
		protocolError(w, err)
		return
	}
	response(w, view)
}
