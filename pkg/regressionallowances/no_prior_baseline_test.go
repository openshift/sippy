package regressionallowances

import (
	"encoding/json"
	"testing"

	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fullVariants(platform string) crtest.ColumnIdentification {
	return crtest.ColumnIdentification{Variants: map[string]string{
		"Platform":     platform,
		"Architecture": "amd64",
		"Network":      "ovn",
		"Topology":     "ha",
		"FeatureSet":   "default",
		"Upgrade":      "none",
		"Suite":        "serial",
		"Installer":    "ipi",
	}}
}

func optInRegression(id string) IntentionalRegression {
	return IntentionalRegression{
		JiraComponent:             "Networking / ovn-kubernetes",
		TestID:                    id,
		TestName:                  "test " + id,
		Variant:                   fullVariants("aws"),
		NoPriorBaseline:           true,
		RegressedSuccesses:        2,
		RegressedFailures:         3,
		RegressedFlakes:           0,
		JiraBug:                   "https://redhat.atlassian.net/browse/OCPBUGS-000000",
		ReasonToAllowInsteadOfFix: "test reason",
	}
}

// removeTestRegression deletes a single key from the global map so the tests
// leave the embedded allowance registry unchanged for other tests.
func removeTestRegression(rel release, id string, variant crtest.ColumnIdentification) {
	if m := intentionalRegressions[rel]; m != nil {
		delete(m, keyFor(id, variant))
	}
}

// Test_NoPriorBaselineValidOptIn covers the explicit opt-in with no previous release/counts:
// it loads, is keyed by the exact release/test/full-variant match, and its tolerated pass
// rate is derived only from the regressed counts.
func Test_NoPriorBaselineValidOptIn(t *testing.T) {
	in := optInRegression("optin-valid")
	require.NoError(t, addIntentionalRegression("5.1", in))
	t.Cleanup(func() { removeTestRegression("5.1", in.TestID, in.Variant) })

	got := IntentionalRegressionFor("5.1", in.Variant, in.TestID)
	require.NotNil(t, got, "exact release/test/full-variant match must find the opt-in allowance")
	assert.True(t, got.NoPriorBaseline)
	assert.InDelta(t, 0.4, got.RegressedPassPercentage(false), 0.0001) // (2 successes + 0 flakes) / (2 + 3 + 0)
	assert.InDelta(t, 0.0, got.PreviousPassPercentage(false), 0.0001)  // no counts: no prior bar
}

// Test_NoPriorBaselineJSONRoundTrip ensures the serialized config form (including the
// lowercase key spelling) unmarshals into the opt-in and passes loader validation.
func Test_NoPriorBaselineJSONRoundTrip(t *testing.T) {
	payload := `[
	  {
	    "JiraComponent": "Networking / ovn-kubernetes",
	    "TestID": "openshift-tests:jsonoptin",
	    "TestName": "test json optin",
	    "noPriorBaseline": true,
	    "variant": {"variants": {"Platform": "aws", "Architecture": "amd64", "Network": "ovn",
	        "Topology": "ha", "FeatureSet": "default", "Upgrade": "none", "Suite": "serial",
	        "Installer": "ipi"}},
	    "PreviousSuccesses": 0,
	    "PreviousFailures": 0,
	    "PreviousFlakes": 0,
	    "RegressedSuccesses": 2,
	    "RegressedFailures": 3,
	    "RegressedFlakes": 0,
	    "JiraBug": "https://redhat.atlassian.net/browse/OCPBUGS-000000",
	    "ReasonToAllowInsteadOfFix": "test reason"
	  }
	]`
	var rows []IntentionalRegression
	require.NoError(t, json.Unmarshal([]byte(payload), &rows))
	require.Len(t, rows, 1)
	require.NoError(t, addIntentionalRegression("5.1", rows[0]))
	t.Cleanup(func() { removeTestRegression("5.1", rows[0].TestID, rows[0].Variant) })

	require.NotNil(t, IntentionalRegressionFor("5.1", rows[0].Variant, rows[0].TestID))
}

// Test_NoPriorBaselineRejectsPriorData covers invalid prior data on an opt-in row:
// a previous release or any nonzero previous count must be rejected, and the rejected
// row must not be registered.
func Test_NoPriorBaselineRejectsPriorData(t *testing.T) {
	withRelease := optInRegression("optin-bad-release")
	withRelease.PreviousRelease = "5.0"
	err := addIntentionalRegression("5.1", withRelease)
	assert.EqualError(t, err, "PreviousRelease must not be specified when NoPriorBaseline is true")
	assert.Nil(t, IntentionalRegressionFor("5.1", withRelease.Variant, withRelease.TestID))

	withSuccesses := optInRegression("optin-bad-successes")
	withSuccesses.PreviousSuccesses = 1
	err = addIntentionalRegression("5.1", withSuccesses)
	assert.EqualError(t, err, "previous counts must be zero when NoPriorBaseline is true")
	assert.Nil(t, IntentionalRegressionFor("5.1", withSuccesses.Variant, withSuccesses.TestID))

	withFailures := optInRegression("optin-bad-failures")
	withFailures.PreviousFailures = 5
	err = addIntentionalRegression("5.1", withFailures)
	assert.EqualError(t, err, "previous counts must be zero when NoPriorBaseline is true")
	assert.Nil(t, IntentionalRegressionFor("5.1", withFailures.Variant, withFailures.TestID))

	withFlakes := optInRegression("optin-bad-flakes")
	withFlakes.PreviousFlakes = 2
	err = addIntentionalRegression("5.1", withFlakes)
	assert.EqualError(t, err, "previous counts must be zero when NoPriorBaseline is true")
	assert.Nil(t, IntentionalRegressionFor("5.1", withFlakes.Variant, withFlakes.TestID))

	// opt-in rows still need failures now for there to be a regression
	noFailures := optInRegression("optin-no-failures")
	noFailures.RegressedFailures = 0
	err = addIntentionalRegression("5.1", noFailures)
	assert.EqualError(t, err, "regressedFailures must be specified")
	assert.Nil(t, IntentionalRegressionFor("5.1", noFailures.Variant, noFailures.TestID))
}

// Test_LegacyValidationUnchanged pins the legacy (non opt-in) loader behavior:
// previous release required, the previous-vs-regressed comparison enforced with
// the original error strings, and a valid legacy row still loading.
func Test_LegacyValidationUnchanged(t *testing.T) {
	noPrevious := optInRegression("legacy-no-previous")
	noPrevious.NoPriorBaseline = false
	err := addIntentionalRegression("5.1", noPrevious)
	assert.EqualError(t, err, "PreviousRelease must be specified")

	inverted := optInRegression("legacy-inverted")
	inverted.NoPriorBaseline = false
	inverted.PreviousRelease = "5.0"
	inverted.PreviousSuccesses = 2
	inverted.PreviousFailures = 3 // 40% pass
	inverted.RegressedSuccesses = 8
	inverted.RegressedFailures = 2 // 80% pass: regressed may not exceed previous
	err = addIntentionalRegression("5.1", inverted)
	assert.EqualError(t, err, "regressedPassPercentage must be less than previousPassPercentage")
	assert.Nil(t, IntentionalRegressionFor("5.1", inverted.Variant, inverted.TestID))

	valid := optInRegression("legacy-valid")
	valid.NoPriorBaseline = false
	valid.PreviousRelease = "5.0"
	valid.PreviousSuccesses = 10
	valid.PreviousFailures = 0 // 100% pass > 40% regressed
	require.NoError(t, addIntentionalRegression("5.1", valid))
	t.Cleanup(func() { removeTestRegression("5.1", valid.TestID, valid.Variant) })

	got := IntentionalRegressionFor("5.1", valid.Variant, valid.TestID)
	require.NotNil(t, got)
	assert.False(t, got.NoPriorBaseline)
}

// Test_NoPriorBaselineUnmatchedBucket covers the exact-key isolation: the same test ID
// under a different variant (platform) or a different release returns no allowance.
func Test_NoPriorBaselineUnmatchedBucket(t *testing.T) {
	in := optInRegression("optin-unmatched")
	require.NoError(t, addIntentionalRegression("5.1", in))
	t.Cleanup(func() { removeTestRegression("5.1", in.TestID, in.Variant) })

	assert.Nil(t, IntentionalRegressionFor("5.1", fullVariants("gcp"), in.TestID),
		"a differing variant bucket must not match")
	assert.Nil(t, IntentionalRegressionFor("5.0", in.Variant, in.TestID),
		"a differing release must not match")
	assert.Nil(t, IntentionalRegressionFor("5.1", in.Variant, "some-other-test-id"),
		"a differing test ID must not match")
}
