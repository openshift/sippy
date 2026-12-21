package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift/sippy/pkg/disruptionscan"
	"github.com/openshift/sippy/test/e2e/util"
)

func disruptionScanGet(t *testing.T, path string) (int, []byte) {
	t.Helper()
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Get(util.BuildE2EURL(path))
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

// disruptionScanEnabled reports whether the e2e server serves the scan. scripts/e2e.sh passes
// --disruption-scan-config, but the scan also needs BigQuery, which the postgres data provider lacks.
func disruptionScanEnabled(t *testing.T) bool {
	t.Helper()
	var capabilities []string
	require.NoError(t, util.SippyGet("/api/capabilities", &capabilities))
	return slices.Contains(capabilities, "disruption_scan")
}

// TestDisruptionScanUnavailableWhenDisabled checks that a server without the disruption_scan
// capability neither serves the route, cached or not, nor advertises it.
func TestDisruptionScanUnavailableWhenDisabled(t *testing.T) {
	if disruptionScanEnabled(t) {
		t.Skip("the e2e server serves the disruption scan")
	}
	for _, query := range []string{"", "?as_of=2026-11-20", "?as_of=yesterday"} {
		status, body := disruptionScanGet(t, "/api/disruption/scan"+query)
		assert.Equal(t, http.StatusNotImplemented, status, "query %q: %s", query, body)
		assert.Contains(t, string(body), "not capable", "query %q", query)
	}

	var endpoints []struct {
		Path string `json:"path"`
	}
	require.NoError(t, util.SippyGet("/api", &endpoints))
	for _, ep := range endpoints {
		assert.NotEqual(t, "/api/disruption/scan", ep.Path, "/api advertises a route the server does not serve")
	}
}

func TestDisruptionScanRejectsInvalidAsOf(t *testing.T) {
	if !disruptionScanEnabled(t) {
		t.Skip("the e2e server does not serve the disruption scan; it needs BigQuery")
	}
	for _, asOf := range []string{"yesterday", "2026-02-30", "2026-11-20T00:00:00Z"} {
		t.Run(asOf, func(t *testing.T) {
			status, body := disruptionScanGet(t, "/api/disruption/scan?as_of="+asOf)
			assert.Equal(t, http.StatusBadRequest, status, string(body))
			var failure map[string]any
			require.NoError(t, json.Unmarshal(body, &failure))
			assert.Equal(t, "as_of", failure["errorParam"])
		})
	}
}

// TestDisruptionScan checks the response contract on a server that serves the scan.
func TestDisruptionScan(t *testing.T) {
	if !disruptionScanEnabled(t) {
		t.Skip("the e2e server does not serve the disruption scan; it needs BigQuery")
	}
	status, body := disruptionScanGet(t, "/api/disruption/scan")
	require.Equal(t, http.StatusOK, status, string(body))

	var scan disruptionscan.Scan
	require.NoError(t, json.Unmarshal(body, &scan))
	assert.False(t, scan.Replay)
	assert.NotEmpty(t, scan.Status)
	assert.NotEmpty(t, scan.Config.Rules)
	assert.Positive(t, scan.Config.Freshness.MaxRawRunAgeHours)
	assert.NotEmpty(t, scan.Links["self"])
	assert.NotEmpty(t, scan.Links["current"])
	for _, rel := range scan.Releases {
		assert.NotEmpty(t, rel.Freshness.State, rel.Release)
		assert.LessOrEqual(t, rel.Coverage.Qualifying, rel.Coverage.Assessable, rel.Release)
		assert.LessOrEqual(t, rel.Coverage.Assessable, rel.Coverage.Scanned, rel.Release)
	}
	for i, s := range scan.Series {
		assert.Equal(t, i+1, s.Rank)
		assert.NotEmpty(t, s.Matches)
	}

	if scan.ReportDate == nil {
		return
	}
	previous, ok := scan.Links["previous_report"]
	require.True(t, ok)
	// Links are root-relative, so resolve them against the e2e server.
	var replay disruptionscan.Scan
	require.NoError(t, util.SippyGet(previous, &replay))
	assert.True(t, replay.Replay)
	require.NotNil(t, replay.ReportDate)
	assert.Equal(t, scan.ReportDate.AddDays(-1), *replay.ReportDate)
}
