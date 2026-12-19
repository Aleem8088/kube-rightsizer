package prom

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRangeQuery(t *testing.T) {
	var gotAuth, gotQuery, gotStep, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query_range" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		gotQuery = r.Form.Get("query")
		gotStep = r.Form.Get("step")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
		  "status": "success",
		  "warnings": ["partial response"],
		  "data": {"resultType": "matrix", "result": [
		    {"metric": {"namespace": "shop", "pod": "web-abc-12345", "container": "app"},
		     "values": [[1700000000, "0.25"], [1700000060, "NaN"], [1700000120, "0.5"]]},
		    {"metric": {"namespace": "shop", "pod": "web-abc-12345"},
		     "values": [[1700000000, "1"]]},
		    {"metric": {"namespace": "shop", "pod": "web-abc-67890", "container": "app"},
		     "values": [[1700000000, "+Inf"]]}
		  ]}}`))
	}))
	defer srv.Close()

	c, err := New(Config{URL: srv.URL, BearerToken: "s3cret", UserAgent: "kube-rightsizer/test"})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Unix(1700000000, 0)
	series, warnings, err := c.RangeQuery(context.Background(), `up{job="x"}`, start, start.Add(2*time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer s3cret" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotUA != "kube-rightsizer/test" {
		t.Errorf("User-Agent = %q", gotUA)
	}
	if gotQuery != `up{job="x"}` || gotStep != "60" {
		t.Errorf("query = %q step = %q", gotQuery, gotStep)
	}
	if len(warnings) != 1 || warnings[0] != "partial response" {
		t.Errorf("warnings = %v", warnings)
	}
	// The series without a container label and the all-Inf series are dropped,
	// and the NaN point is removed.
	if len(series) != 1 {
		t.Fatalf("got %d series, want 1: %+v", len(series), series)
	}
	s := series[0]
	if s.Namespace != "shop" || s.Pod != "web-abc-12345" || s.Container != "app" {
		t.Errorf("labels = %+v", s)
	}
	if len(s.Samples) != 2 || s.Samples[0].V != 0.25 || s.Samples[1].V != 0.5 || !s.Samples[1].T.Equal(start.Add(2*time.Minute)) {
		t.Errorf("samples = %+v", s.Samples)
	}
}

func TestNoTokenSendsNoAuthorization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := r.Header.Get("Authorization"); h != "" {
			t.Errorf("unexpected Authorization header %q", h)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": []any{}}})
	}))
	defer srv.Close()
	c, err := New(Config{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	series, _, err := c.RangeQuery(context.Background(), "up", now.Add(-time.Hour), now, time.Minute)
	if err != nil || len(series) != 0 {
		t.Fatalf("series=%v err=%v", series, err)
	}
}

func TestRangeQueryErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.Form.Get("query"), "bad") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"status":"error","errorType":"bad_data","error":"parse error"}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`unauthorized`))
	}))
	defer srv.Close()
	c, err := New(Config{URL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, _, err := c.RangeQuery(context.Background(), "bad(", now.Add(-time.Hour), now, time.Minute); err == nil || !strings.Contains(err.Error(), "parse error") {
		t.Errorf("want parse error, got %v", err)
	}
	if _, _, err := c.RangeQuery(context.Background(), "up", now.Add(-time.Hour), now, time.Minute); err == nil {
		t.Error("want error for 401")
	}
	if _, _, err := c.RangeQuery(context.Background(), "up", now.Add(-30*24*time.Hour), now, time.Minute); err == nil || !strings.Contains(err.Error(), "increase the step") {
		t.Errorf("want too-many-points error, got %v", err)
	}
}

func TestNewValidatesConfig(t *testing.T) {
	for _, u := range []string{"", "localhost:9090", "ftp://x", "http://"} {
		if _, err := New(Config{URL: u}); err == nil {
			t.Errorf("New(%q) should fail", u)
		}
	}
	if _, err := New(Config{URL: "https://prom.example", CAFile: "does-not-exist.pem"}); err == nil {
		t.Error("missing CA file should fail")
	}
}
