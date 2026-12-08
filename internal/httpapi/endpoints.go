package httpapi

import "net/http"

func (s *Server) probeEndpoint(w http.ResponseWriter, r *http.Request) {
	result, err := s.accounts.ProbeEndpointWith(r.Context(), r.PathValue("id"), s.config.EndpointProber)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, result)
}

func (s *Server) retireEndpoint(w http.ResponseWriter, r *http.Request) {
	endpoint, affected, err := s.accounts.RetireEndpoint(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	for _, id := range affected {
		s.scheduler.Cancel(id)
	}
	writeJSON(w, 200, endpoint)
}

func (s *Server) restoreEndpoint(w http.ResponseWriter, r *http.Request) {
	endpoint, wake, err := s.accounts.RestoreEndpoint(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	if wake {
		s.scheduler.Wake()
	}
	writeJSON(w, 200, endpoint)
}
