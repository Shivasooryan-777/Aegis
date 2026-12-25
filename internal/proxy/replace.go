package proxy

import "net/http"

// ReplaceForTest makes AEGIS send its calls through another sender and take its
// random numbers, from 0 up to 1, from another source. It is for tests that
// play the provider and must be repeatable. Call it before the first request.
func (s *Server) ReplaceForTest(provider http.RoundTripper, random func() float64) {
	s.sender, s.random = provider, random
}
