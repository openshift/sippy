package sippyserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"cloud.google.com/go/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	base := "https://sippy.example.com"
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
			scan:  disruptionscan.Scan{ReportDate: &report},
			today: mustDate("2026-11-21"),
			want: disruptionscan.Links{
				"self":            base + "/api/disruption/scan",
				"current":         base + "/api/disruption/scan",
				"previous_report": base + "/api/disruption/scan?as_of=2026-11-19",
			},
		},
		{
			name:  "replay keeps the release filter and links the next report",
			req:   disruptionscan.Request{AsOf: &report, Release: "4.22"},
			scan:  disruptionscan.Scan{ReportDate: &report, Replay: true},
			today: mustDate("2026-12-01"),
			want: disruptionscan.Links{
				"self":            base + "/api/disruption/scan?as_of=2026-11-20&release=4.22",
				"current":         base + "/api/disruption/scan?release=4.22",
				"previous_report": base + "/api/disruption/scan?as_of=2026-11-19&release=4.22",
				"next_report":     base + "/api/disruption/scan?as_of=2026-11-21&release=4.22",
			},
		},
		{
			name:  "replay of today has no next report",
			req:   disruptionscan.Request{AsOf: &report},
			scan:  disruptionscan.Scan{ReportDate: &report, Replay: true},
			today: report,
			want: disruptionscan.Links{
				"self":            base + "/api/disruption/scan?as_of=2026-11-20",
				"current":         base + "/api/disruption/scan",
				"previous_report": base + "/api/disruption/scan?as_of=2026-11-19",
			},
		},
		{
			name:  "no report date",
			today: report,
			want: disruptionscan.Links{
				"self":    base + "/api/disruption/scan",
				"current": base + "/api/disruption/scan",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, disruptionScanLinks(base, tt.req, tt.scan, tt.today))
		})
	}
}

func TestJSONDisruptionScan(t *testing.T) {
	report := mustDate("2026-11-20")
	ok := scanRunnerFunc(func(_ context.Context, req disruptionscan.Request) (disruptionscan.Scan, error) {
		return disruptionscan.Scan{ReportDate: req.AsOf, Replay: req.AsOf != nil, Status: disruptionscan.StatusNoQualifyingChange}, nil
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
		{"no BigQuery", nil, "", http.StatusNotImplemented, "requires BigQuery"},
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{}
			if tt.scanner != nil {
				s.SetDisruptionScanner(tt.scanner)
			}
			rec := httptest.NewRecorder()
			s.jsonDisruptionScan(rec, httptest.NewRequest(http.MethodGet, "http://sippy.example.com/api/disruption/scan"+tt.query, nil))
			assert.Equal(t, tt.wantStatus, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), tt.wantBody)
			assert.NotContains(t, rec.Body.String(), "secret details")
		})
	}

	t.Run("response carries links", func(t *testing.T) {
		s := &Server{}
		s.SetDisruptionScanner(ok)
		rec := httptest.NewRecorder()
		s.jsonDisruptionScan(rec, httptest.NewRequest(http.MethodGet, "http://sippy.example.com/api/disruption/scan?as_of="+report.String(), nil))
		require.Equal(t, http.StatusOK, rec.Code)
		var got disruptionscan.Scan
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
		assert.Equal(t, "http://sippy.example.com/api/disruption/scan?as_of=2026-11-20", got.Links["self"])
		assert.Equal(t, &report, got.ReportDate)
	})
}
