package regressionallowances

import (
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/openshift/sippy/pkg/apis/api/componentreport/crtest"
	"github.com/openshift/sippy/pkg/componentreadiness/resolvedissues"
	"k8s.io/apimachinery/pkg/util/sets"

	log "github.com/sirupsen/logrus"
)

type IntentionalRegression struct {
	JiraComponent             string
	TestID                    string
	TestName                  string
	Variant                   crtest.ColumnIdentification
	PreviousSuccesses         int
	PreviousFailures          int
	PreviousFlakes            int
	RegressedSuccesses        int
	RegressedFailures         int
	RegressedFlakes           int
	PreviousRelease           string
	JiraBug                   string
	ReasonToAllowInsteadOfFix string

	// NoPriorBaseline is an explicit opt-in for a test that has never run before in a
	// comparable baseline (e.g. a new test whose basis-release bucket is empty). When set,
	// the allowance must not carry any previous release or counts, and the previous-versus-
	// regressed pass rate comparison does not apply: there is no prior bar to compare to.
	// At analysis time the allowance is only ever applied to reports with zero baseline
	// observations; it can never supply or adjust a real baseline.
	NoPriorBaseline bool
}

type release string

var intentionalRegressions = map[release]map[string]IntentionalRegression{}

type regressionKey struct {
	TestID  string
	Variant crtest.ColumnIdentification
}

func IntentionalRegressionFor(releaseString string, variant crtest.ColumnIdentification, testID string) *IntentionalRegression {
	var targetMap map[string]IntentionalRegression
	var ok bool
	if targetMap, ok = intentionalRegressions[release(releaseString)]; !ok {
		return nil
	}

	inKey := keyFor(testID, variant)
	if t, ok := targetMap[inKey]; ok {
		log.Debugf("found approved regression: %+v", t)
		return &t
	}
	return nil
}

func (i *IntentionalRegression) RegressedPassPercentage(flakeAsFailure bool) float64 {
	return crtest.CalculatePassRate(i.RegressedSuccesses, i.RegressedFailures, i.RegressedFlakes, flakeAsFailure)
}

func (i *IntentionalRegression) PreviousPassPercentage(flakeAsFailure bool) float64 {
	return crtest.CalculatePassRate(i.PreviousSuccesses, i.PreviousFailures, i.PreviousFlakes, flakeAsFailure)
}

func keyFor(testID string, variant crtest.ColumnIdentification) string {
	key := regressionKey{
		TestID: testID,
		Variant: crtest.ColumnIdentification{
			Variants: variant.Variants,
		},
	}
	k, err := json.Marshal(key)
	if err != nil {
		log.WithError(err).Errorf("error marshalling regressionKey")
	}
	return string(k)
}

func parseRegressionKey(key string) (regressionKey, error) {
	var result regressionKey
	if err := json.Unmarshal([]byte(key), &result); err != nil {
		return regressionKey{}, err
	}
	return result, nil
}

func mustAddIntentionalRegression(release release, in IntentionalRegression) {
	if err := addIntentionalRegression(release, in); err != nil {
		panic(err)
	}
}

func addIntentionalRegression(release release, in IntentionalRegression) error {
	if len(in.JiraComponent) == 0 {
		return fmt.Errorf("jiraComponent must be specified")
	}
	if len(in.TestID) == 0 {
		return fmt.Errorf("testID must be specified")
	}
	if len(in.TestName) == 0 {
		return fmt.Errorf("testName must be specified")
	}
	if in.NoPriorBaseline {
		// Explicit opt-in for a test with no prior baseline: no previous release or counts
		// may be supplied, and the previous-vs-regressed pass rate comparison is skipped
		// because there is no prior bar for this bucket.
		if len(in.PreviousRelease) != 0 {
			return fmt.Errorf("PreviousRelease must not be specified when NoPriorBaseline is true")
		}
		if in.PreviousSuccesses != 0 || in.PreviousFailures != 0 || in.PreviousFlakes != 0 {
			return fmt.Errorf("previous counts must be zero when NoPriorBaseline is true")
		}
	} else {
		if len(in.PreviousRelease) == 0 {
			return fmt.Errorf("PreviousRelease must be specified")
		}
		// there must be failures now for there to be a regression
		if in.RegressedFailures <= 0 {
			return fmt.Errorf("regressedFailures must be specified")
		}
		if in.PreviousPassPercentage(false) <= in.RegressedPassPercentage(false) {
			return fmt.Errorf("regressedPassPercentage must be less than previousPassPercentage")
		}
	}
	// there must be failures now for there to be a regression, for opt-in rows as well
	if in.RegressedFailures <= 0 {
		return fmt.Errorf("regressedFailures must be specified")
	}
	if len(in.ReasonToAllowInsteadOfFix) == 0 {
		return fmt.Errorf("reasonToAllowInsteadOfFix must be specified")
	}
	if _, err := url.ParseRequestURI(in.JiraBug); err != nil {
		return fmt.Errorf("jiraBug must be a valid URL")
	}
	for _, v := range sets.List(resolvedissues.TriageMatchVariants) {
		if _, ok := in.Variant.Variants[v]; !ok {
			return fmt.Errorf("%s must be specified", v)
		}
	}

	var targetMap map[string]IntentionalRegression
	var ok bool
	if targetMap, ok = intentionalRegressions[release]; !ok {
		targetMap = map[string]IntentionalRegression{}
		intentionalRegressions[release] = targetMap
	}

	inKey := keyFor(in.TestID, in.Variant)
	if _, ok := targetMap[inKey]; ok {
		return fmt.Errorf("test %q was already added", in.TestID)
	}

	targetMap[inKey] = in

	return nil
}
