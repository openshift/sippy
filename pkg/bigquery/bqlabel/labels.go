package bqlabel

import (
	"os"
	"strings"
	"unicode"

	"cloud.google.com/go/bigquery"
	"github.com/sirupsen/logrus"
)

type Context struct {
	OperationalContext
	RequestContext
}

// OperationalContext defines static labels that are known when the runtime begins
type OperationalContext struct {
	App         AppValue // the runtime in use, mostly "sippy"
	Command     string   // subcommand e.g. "load"
	Environment EnvValue // where/how is this running e.g. cli, cloud function, cron
	Host        string   // hostname... often a pod, or a developer's host
	Operator    string   // who is responsible for the execution e.g. developer or service account
}

// RequestContext defines labels that are set dynamically based on request context
type RequestContext struct {
	Query   QueryValue // consistent name for query being run, e.g. "component-readiness-job-variants"
	User    string     // username that made the request if known, otherwise the operator
	IP      string     // IP address of the requestor (for web requests)
	URIPath string     // path of the request (for web requests, e.g. "/api/v1/release")
}
type AppValue string
type EnvValue string
type QueryValue string

const (
	// keys must conform to BigQuery label naming requirements:
	// https://docs.cloud.google.com/bigquery/docs/labels-intro#requirements
	// must be lowercase letters, digits, underscores, or dashes; start with a letter; and be 1-63 characters long.
	// adding an invalid key will result in a query failure, so don't do that.

	KeyApp      = "client-application"
	KeyCmd      = "client-command"
	KeyEnv      = "client-env"
	KeyHost     = "client-host"
	KeyOperator = "client-operator"
	KeyQuery    = "query-details"
	KeyUser     = "request-user"
	KeyIP       = "request-ip"
	KeyURI      = "request-uri"

	// valid values for App

	AppSippy        AppValue = "sippy"
	AppCiDataLoader AppValue = "ci-data-loader"

	// valid values for Environment

	EnvCli           EnvValue = "cli"
	EnvDaemon        EnvValue = "daemon"
	EnvWeb           EnvValue = "sippy-web"
	EnvWebAuth       EnvValue = "sippy-auth"
	EnvWebQE         EnvValue = "sippy-qe"
	EnvCron          EnvValue = "cron"
	EnvCloudFunction EnvValue = "cloud-function"

	// valid values for Query (add as needed for new queries)

	CRJobVariants                       QueryValue = "component-readiness-job-variants"
	CRJunitColumnCount                  QueryValue = "component-readiness-junit-column-count"
	CRJunitBase                         QueryValue = "component-readiness-junit-base"
	CRJunitSample                       QueryValue = "component-readiness-junit-sample"
	CRJunitFallback                     QueryValue = "component-readiness-junit-fallback"
	CRViewJobs                          QueryValue = "component-readiness-view-jobs"
	TDJunitBase                         QueryValue = "test-details-junit-base"
	TDJunitSample                       QueryValue = "test-details-junit-sample"
	DisruptionDelta                     QueryValue = "disruption-delta"
	ReleaseAllReleases                  QueryValue = "release-all-releases"
	BugLoaderFetchBugs                  QueryValue = "bug-loader-fetch-bugs"
	BugLoaderTestBugs                   QueryValue = "bug-loader-test-bugs"
	BugLoaderJobBugs                    QueryValue = "bug-loader-job-bugs"
	ProwLoaderProwJobs                  QueryValue = "prow-loader-prow-jobs"
	ProwLoaderJobLabels                 QueryValue = "prow-loader-job-labels"
	VariantRegistryDeleteJobBatch       QueryValue = "variant-registry-delete-job-batch"
	VariantRegistryDeleteVariant        QueryValue = "variant-registry-delete-variant"
	VariantRegistryUpdateVariant        QueryValue = "variant-registry-update-variant"
	VariantRegistryLoadCurrentVariants  QueryValue = "variant-registry-load-current-variants"
	VariantRegistryLoadExpectedVariants QueryValue = "variant-registry-load-expected-variants"
	VariantJiraMap                      QueryValue = "variant-jira-mapping"
	TestOutputs                         QueryValue = "test-outputs"
	TestResults                         QueryValue = "test-results"
	TestResultsOverall                  QueryValue = "test-results-overall"
	JobRunLabels                        QueryValue = "job-run-labels"
	JobRunLabelsReEvaluate              QueryValue = "job-run-labels-reevaluate"
	JobRunLabelsReEvaluateDelete        QueryValue = "job-run-labels-reevaluate-delete"
	InfraFailureBackfill                QueryValue = "infra-failure-backfill"
	JobRunHighRisk                      QueryValue = "job-run-high-risk"
	JobRuns                             QueryValue = "job-runs"
	JobVariants                         QueryValue = "job-variants"
	PRTestResults                       QueryValue = "pr-test-results"
	CacheLookup                         QueryValue = "cache-lookup"
	GATestStatusLoader                  QueryValue = "ga-test-status-loader"
	BackendDisruptionByRun              QueryValue = "backend-disruption-by-run"
	VerifyProwJobs                      QueryValue = "verify-prow-jobs"
	DisruptionScanLatestDates           QueryValue = "disruption-scan-latest-dates"
	DisruptionScanLatestRawRuns         QueryValue = "disruption-scan-latest-raw-runs"
	DisruptionScanPercentiles           QueryValue = "disruption-scan-percentiles"
	DisruptionScanRanges                QueryValue = "disruption-scan-ranges"
)

// sanitizeLabelValue sanitizes a label value to meet BigQuery requirements:
// - Lowercase all characters
// - Replace invalid characters with underscores
// - Truncate to 63 characters maximum
// Valid characters are: lowercase letters, digits, underscores, and dashes
func sanitizeLabelValue(value string) string {
	if value == "" {
		return ""
	}

	// Lowercase the entire string
	value = strings.ToLower(value)

	// Replace invalid characters with underscores
	runes := []rune(value)
	for idx, r := range runes {
		if !unicode.IsLower(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			runes[idx] = '_'
		}
	}

	// Truncate to 63 characters
	if len(runes) > 63 {
		runes = runes[:63]
	}

	return string(runes)
}

func (x Context) ApplyLabels(query *bigquery.Query) {
	labels := map[string]string{
		KeyApp:      string(x.App),
		KeyCmd:      x.Command,
		KeyEnv:      string(x.Environment),
		KeyHost:     x.Host,
		KeyOperator: x.Operator,
		KeyUser:     x.User,
		KeyQuery:    string(x.Query),
	}
	if x.Operator == "" {
		labels[KeyOperator] = os.Getenv("USER")
		// by default USER envvar is empty in prod containers.
		// it can be explicitly set in prod to serve as the default service operator here.
		// or in a developer's environment it is usually set to their user by default.
	}
	if x.User == "" {
		/*	[lmeyer 2026-02-09]
			The point of labeling "user" is to later answer the question "who requested all this data?"
			* In the case where automation is running (marked by env vars set only in production pods),
			  no external user initiated the request, so the automation itself is considered the requestor
			  and recorded in the RequestContext.
			* Where a developer is running the code at the command line or in a debugger, we can assume
			  they are also responsible for the requests, so the USER env var is recorded as requestor.
			* Where a web request is made, sippy-auth knows authenticated requestors and records them
			  in the RequestContext.
			* For web requests without auth, several options could make sense:
			  * omit the user label entirely (disclaim knowledge of the requestor)
			  * set an empty user label (include request in label filters but aggregate as "no requestor")
			  * count operator as the user (when aggregating by user, at least distinguish the conduit)
			  For now, while the last option seems least semantically correct, it also seems most likely
			  to be helpful in providing context to determine what led to data usage.
		*/
		labels[KeyUser] = labels[KeyOperator]
	}
	if x.Host == "" {
		labels[KeyHost] = os.Getenv("HOSTNAME")
	}
	if x.IP != "" {
		labels[KeyIP] = x.IP
	}
	if x.URIPath != "" {
		labels[KeyURI] = x.URIPath
	}

	// Sanitize all label values to meet BigQuery requirements
	sanitizedLabels := make(map[string]string, len(labels))
	for key, value := range labels {
		sanitizedLabels[key] = sanitizeLabelValue(value)
	}

	logrus.Debugf("Sanitized labels for query: %+v", sanitizedLabels)
	query.Labels = sanitizedLabels
}
