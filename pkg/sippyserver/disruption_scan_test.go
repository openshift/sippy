package sippyserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift/sippy/pkg/api/componentreadiness/dataprovider/postgres"
	"github.com/openshift/sippy/pkg/disruptionscan"
)

// scanRunnerFunc adapts a function to disruptionScanRunner.
type scanRunnerFunc func(context.Context, disruptionscan.Request) (disruptionscan.Scan, error)

func (f scanRunnerFunc) Scan(ctx context.Context, req disruptionscan.Request) (disruptionscan.Scan, error) {
	return f(ctx, req)
}

func mustDate(s string) civil.Date {
	d, err := civil.ParseDate(s)
	if err != nil {
		panic(err)
	}
	return d
}

func TestParseDisruptionScanRequest(t *testing.T) {
	asOf := mustDate("2026-11-20")
	tests := []struct {
		name    string
		query   string
		want    disruptionscan.Request
		wantErr bool
	}{
		{"current scan", "", disruptionscan.Request{}, false},
		{"replay", "as_of=2026-11-20", disruptionscan.Request{AsOf: &asOf}, false},
		{"replay of one release", "as_of=2026-11-20&release=4.22", disruptionscan.Request{AsOf: &asOf, Release: "4.22"}, false},
		{"timestamp is not a date", "as_of=2026-11-20T00:00:00Z", disruptionscan.Request{}, true},
		{"invalid date", "as_of=2026-02-30", disruptionscan.Request{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := url.ParseQuery(tt.query)
			require.NoError(t, err)
			got, err := parseDisruptionScanRequest(q)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestDisruptionScanLinks(t *testing.T) {
	report := mustDate("2026-11-20")
	tests := []struct {
		name  string
		req   disruptionscan.Request
		scan  disruptionscan.Scan
		today civil.Date
		want  disruptionscan.Links
	}{
		{
			name:  "current scan",
			scan:  disruptionscan.Scan{Provenance: disruptionscan.Provenance{ReportDate: &report}},
			today: mustDate("2026-11-21"),
			want: disruptionscan.Links{
				"self":            disruptionScanPath,
				"current":         disruptionScanPath,
				"previous_report": disruptionScanPath + "?as_of=2026-11-19",
			},
		},
		{
			name:  "replay keeps the release filter and links the next report",
			req:   disruptionscan.Request{AsOf: &report, Release: "4.22"},
			scan:  disruptionscan.Scan{Provenance: disruptionscan.Provenance{ReportDate: &report, Replay: true}},
			today: mustDate("2026-12-01"),
			want: disruptionscan.Links{
				"self":            disruptionScanPath + "?as_of=2026-11-20&release=4.22",
				"current":         disruptionScanPath + "?release=4.22",
				"previous_report": disruptionScanPath + "?as_of=2026-11-19&release=4.22",
				"next_report":     disruptionScanPath + "?as_of=2026-11-21&release=4.22",
			},
		},
		{
			name:  "replay of today has no next report",
			req:   disruptionscan.Request{AsOf: &report},
			scan:  disruptionscan.Scan{Provenance: disruptionscan.Provenance{ReportDate: &report, Replay: true}},
			today: report,
			want: disruptionscan.Links{
				"self":            disruptionScanPath + "?as_of=2026-11-20",
				"current":         disruptionScanPath,
				"previous_report": disruptionScanPath + "?as_of=2026-11-19",
			},
		},
		{
			name:  "no report date",
			today: report,
			want: disruptionscan.Links{
				"self":    disruptionScanPath,
				"current": disruptionScanPath,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, disruptionScanLinks(tt.req, tt.scan, tt.today))
		})
	}
}

func TestJSONDisruptionScan(t *testing.T) {
	report := mustDate("2026-11-20")
	ok := scanRunnerFunc(func(_ context.Context, req disruptionscan.Request) (disruptionscan.Scan, error) {
		return disruptionscan.Scan{Provenance: disruptionscan.Provenance{ReportDate: req.AsOf, Replay: req.AsOf != nil}, Status: disruptionscan.StatusNoQualifyingChange}, nil
	})
	tests := []struct {
		name       string
		scanner    disruptionScanRunner
		query      string
		wantStatus int
		wantBody   string
	}{
		{"replay", ok, "?as_of=2026-11-20", http.StatusOK, `"status":"no_qualifying_change"`},
		{"bad as_of is rejected before checking BigQuery", nil, "?as_of=yesterday", http.StatusBadRequest, "YYYY-MM-DD"},
		{"scan not enabled", nil, "", http.StatusNotImplemented, "requires --disruption-scan-config"},
		{
			"request error from the scanner", scanRunnerFunc(func(context.Context, disruptionscan.Request) (disruptionscan.Scan, error) {
				return disruptionscan.Scan{}, fmt.Errorf("wrapped: %w", &disruptionscan.RequestError{})
			}), "?release=nope", http.StatusBadRequest, `"code":400`,
		},
		{
			"data source failure", scanRunnerFunc(func(context.Context, disruptionscan.Request) (disruptionscan.Scan, error) {
				return disruptionscan.Scan{}, errors.New("bigquery exploded with secret details")
			}), "", http.StatusInternalServerError, "error running disruption scan",
		},
		{
			"unencodable scan is a 500, not a truncated 200", scanRunnerFunc(func(context.Context, disruptionscan.Request) (disruptionscan.Scan, error) {
				return disruptionscan.Scan{Series: []disruptionscan.Series{{Severity: math.Inf(1)}}}, nil
			}), "", http.StatusInternalServerError, "error encoding disruption scan",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{}
			if tt.scanner != nil {
				s.SetDisruptionScanner(tt.scanner)
			}
			rec := httptest.NewRecorder()
			s.jsonDisruptionScan(rec, httptest.NewRequest(http.MethodGet, "http://sippy.example.com"+disruptionScanPath+tt.query, nil))
			assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), tt.wantBody)
			assert.NotContains(t, rec.Body.String(), "secret details")
		})
	}

	t.Run("route requires disruption scan and component readiness capabilities", func(t *testing.T) {
		tests := []struct {
			name         string
			capabilities []string
			wantStatus   int
			wantBody     string
		}{
			{"both capabilities reach the handler", []string{DisruptionScanCapability, ComponentReadinessCapability}, http.StatusOK, `"status":"no_qualifying_change"`},
			{"disruption scan alone is not enough", []string{DisruptionScanCapability}, http.StatusNotImplemented, "not capable"},
			{"component readiness alone is not enough", []string{ComponentReadinessCapability}, http.StatusNotImplemented, "not capable"},
			{"capability missing is unsupported", nil, http.StatusNotImplemented, "not capable"},
			{"other capabilities are not enough", []string{LocalDBCapability}, http.StatusNotImplemented, "not capable"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				s := &Server{capabilities: tt.capabilities}
				s.SetDisruptionScanner(ok)
				route := s.requireCapabilities(disruptionScanCapabilities, s.jsonDisruptionScan)
				rec := httptest.NewRecorder()
				route(rec, httptest.NewRequest(http.MethodGet, disruptionScanPath+"?as_of="+report.String(), nil))
				assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
				assert.Contains(t, rec.Body.String(), tt.wantBody)
			})
		}
	})

	t.Run("response carries links", func(t *testing.T) {
		s := &Server{}
		s.SetDisruptionScanner(ok)
		rec := httptest.NewRecorder()
		s.jsonDisruptionScan(rec, httptest.NewRequest(http.MethodGet, "http://sippy.example.com"+disruptionScanPath+"?as_of="+report.String(), nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var got disruptionscan.Scan
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, disruptionScanPath+"?as_of=2026-11-20", got.Links["self"], "links do not depend on the request origin")
		assert.Equal(t, &report, got.ReportDate)
	})
}

// TestDisruptionScanCapability checks that only a server given a scanner, which serve.go does only
// with --disruption-scan-config, advertises and serves the route.
func TestDisruptionScanCapability(t *testing.T) {
	ok := scanRunnerFunc(func(context.Context, disruptionscan.Request) (disruptionscan.Scan, error) {
		return disruptionscan.Scan{Status: disruptionscan.StatusNoQualifyingChange}, nil
	})
	tests := []struct {
		name       string
		scanner    disruptionScanRunner
		wantCap    bool
		wantStatus int
	}{
		{"without the flag the route is unavailable", nil, false, http.StatusNotImplemented},
		{"with the flag the route is served", ok, true, http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{crDataProvider: postgres.NewPostgresProvider(nil, nil)}
			if tt.scanner != nil {
				s.SetDisruptionScanner(tt.scanner)
			}
			s.determineCapabilities()
			assert.Equal(t, tt.wantCap, slices.Contains(s.capabilities, DisruptionScanCapability))

			route := s.requireCapabilities(disruptionScanCapabilities, s.jsonDisruptionScan)
			rec := httptest.NewRecorder()
			route(rec, httptest.NewRequest(http.MethodGet, disruptionScanPath, nil))
			assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
		})
	}
}

// TestDisruptionScanRequestIgnoresUnknownParameters checks that the scanner, whose cache is keyed on
// the parsed request, sees the same request whatever extra parameters or order a caller uses.
func TestDisruptionScanRequestIgnoresUnknownParameters(t *testing.T) {
	var got []disruptionscan.Request
	s := &Server{}
	s.SetDisruptionScanner(scanRunnerFunc(func(_ context.Context, req disruptionscan.Request) (disruptionscan.Scan, error) {
		got = append(got, req)
		return disruptionscan.Scan{}, nil
	}))
	for _, query := range []string{
		"?as_of=2026-11-20&release=4.22",
		"?release=4.22&as_of=2026-11-20",
		"?x=1&release=4.22&as_of=2026-11-20&AS_OF=2026-11-01",
	} {
		rec := httptest.NewRecorder()
		s.jsonDisruptionScan(rec, httptest.NewRequest(http.MethodGet, disruptionScanPath+query, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	require.Len(t, got, 3)
	assert.Equal(t, got[0], got[1])
	assert.Equal(t, got[0], got[2])
}
