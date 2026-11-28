package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchUsesConfiguredClientAndPreservesRedirect(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("X-Test") != "yes" {
			t.Error("lost request metadata")
		}
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
		w.Write([]byte("redirect"))
	}))
	defer endpoint.Close()
	client := endpoint.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	node.client = client
	defer func() { node.client = nil }()
	got, err := fetch(request{Method: "POST", URL: endpoint.URL, Headers: map[string]string{"X-Test": "yes"}})
	if err != nil || got.Status != 307 || got.Headers.Get("Location") != "/elsewhere" || string(got.Body) != "redirect" {
		t.Fatalf("unexpected result %v %v", got, err)
	}
}
