package testhttp

import (
	"net/http"
	"net/http/httptest"
)

// URL identifies requests passed directly to HTTP handlers by Client.
const URL = "https://formawatch.test"

type RoundTripFunc func(*http.Request) (*http.Response, error)

func (f RoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// Client exercises request construction and response parsing in process. CI
// and restricted environments can run the same tests without listening ports.
func Client(handler http.HandlerFunc) *http.Client {
	return &http.Client{Transport: RoundTripFunc(func(req *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		handler(recorder, req)
		return recorder.Result(), nil
	})}
}
