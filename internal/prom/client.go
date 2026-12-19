// Package prom is a thin wrapper around the Prometheus HTTP API client that
// adds bearer-token auth and flattens range query results into per
// pod/container series.
package prom

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/prometheus/client_golang/api"
	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"
)

// Config describes how to reach Prometheus.
type Config struct {
	URL                string
	BearerToken        string
	CAFile             string
	InsecureSkipVerify bool
	UserAgent          string
}

// Sample is one point of a series.
type Sample struct {
	T time.Time
	V float64
}

// Series is the samples of one container in one pod.
type Series struct {
	Namespace string
	Pod       string
	Container string
	Samples   []Sample
}

// Client runs range queries.
type Client struct {
	api v1.API
}

// New validates the config and builds a client.
func New(cfg Config) (*Client, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid Prometheus URL %q: want http(s)://host[:port][/path]", cfg.URL)
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.CAFile != "" || cfg.InsecureSkipVerify {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if cfg.CAFile != "" {
			pem, err := os.ReadFile(cfg.CAFile)
			if err != nil {
				return nil, fmt.Errorf("reading Prometheus CA file: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, errors.New("no certificates found in Prometheus CA file")
			}
			tlsCfg.RootCAs = pool
		}
		tlsCfg.InsecureSkipVerify = cfg.InsecureSkipVerify //nolint:gosec // explicit opt-in flag for lab clusters
		base.TLSClientConfig = tlsCfg
	}
	var rt http.RoundTripper = base
	rt = &headerRoundTripper{next: rt, token: cfg.BearerToken, userAgent: cfg.UserAgent}
	c, err := api.NewClient(api.Config{Address: cfg.URL, RoundTripper: rt})
	if err != nil {
		return nil, fmt.Errorf("creating Prometheus client: %w", err)
	}
	return &Client{api: v1.NewAPI(c)}, nil
}

type headerRoundTripper struct {
	next      http.RoundTripper
	token     string
	userAgent string
}

func (h *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if h.token != "" {
		req.Header.Set("Authorization", "Bearer "+h.token)
	}
	if h.userAgent != "" {
		req.Header.Set("User-Agent", h.userAgent)
	}
	return h.next.RoundTrip(req)
}

// MaxPointsPerSeries is Prometheus' hard limit for range query resolution.
const MaxPointsPerSeries = 11000

// RangeQuery evaluates query over [start, end] at step and returns one
// Series per (namespace, pod, container) label set. Non-finite values are
// dropped. Warnings from Prometheus are returned alongside the result.
func (c *Client) RangeQuery(ctx context.Context, query string, start, end time.Time, step time.Duration) ([]Series, []string, error) {
	if points := end.Sub(start)/step + 1; points > MaxPointsPerSeries {
		return nil, nil, fmt.Errorf("range of %s at step %s is %d points per series, Prometheus allows %d: increase the step", end.Sub(start), step, points, MaxPointsPerSeries)
	}
	val, warnings, _, err := c.api.QueryRange(ctx, query, v1.Range{Start: start, End: end, Step: step})
	if err != nil {
		return nil, nil, fmt.Errorf("prometheus query %q: %w", query, err)
	}
	matrix, ok := val.(model.Matrix)
	if !ok {
		return nil, nil, fmt.Errorf("prometheus query %q returned %s, want matrix", query, val.Type())
	}
	out := make([]Series, 0, len(matrix))
	for _, s := range matrix {
		series := Series{
			Namespace: string(s.Metric["namespace"]),
			Pod:       string(s.Metric["pod"]),
			Container: string(s.Metric["container"]),
			Samples:   make([]Sample, 0, len(s.Values)),
		}
		for _, p := range s.Values {
			v := float64(p.Value)
			if math.IsNaN(v) || math.IsInf(v, 0) {
				continue
			}
			series.Samples = append(series.Samples, Sample{T: p.Timestamp.Time(), V: v})
		}
		if series.Pod == "" || series.Container == "" || len(series.Samples) == 0 {
			continue
		}
		out = append(out, series)
	}
	return out, warnings, nil
}
