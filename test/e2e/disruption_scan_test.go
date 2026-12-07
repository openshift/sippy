package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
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

func TestDisruptionScanRejectsInvalidAsOf(t *testing.T) {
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

// TestDisruptionScan checks the response contract. The scan reads BigQuery, so a server started
// without it (as scripts/e2e.sh does with the postgres data provider) must say so explicitly: the
// route's capability gate or the handler itself answers 501, depending on which providers exist.
func TestDisruptionScan(t *testing.T) {
	status, body := disruptionScanGet(t, "/api/disruption/scan")
	if status == http.StatusNotImplemented {
		var failure map[string]any
		require.NoError(t, json.Unmarshal(body, &failure))
		message, _ := failure["message"].(string)
		assert.True(t, strings.Contains(message, "requires BigQuery") || strings.Contains(message, "not capable"), message)

		status, body = disruptionScanGet(t, "/api/disruption/scan?as_of=2026-11-20")
		assert.Equal(t, http.StatusNotImplemented, status, "replay needs BigQuery too: %s", body)
		return
	}
	require.Equal(t, http.StatusOK, status, string(body))

	var scan disruptionscan.Scan
	require.NoError(t, json.Unmarshal(body, &scan))
	assert.False(t, scan.Replay)
	assert.NotEmpty(t, scan.Status)
	assert.NotEmpty(t, scan.Config.Rules)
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
