package jobrunscan

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"k8s.io/apimachinery/pkg/util/sets"

	"cloud.google.com/go/bigquery"
	"cloud.google.com/go/civil"
	"cloud.google.com/go/storage"
	"github.com/openshift/sippy/pkg/api/jobartifacts"
	"github.com/openshift/sippy/pkg/apis/cache"
	bqclient "github.com/openshift/sippy/pkg/bigquery"
	"github.com/openshift/sippy/pkg/bigquery/bqlabel"
	jobrunannotator "github.com/openshift/sippy/pkg/componentreadiness/jobrunannotator"
	"github.com/openshift/sippy/pkg/db"
	"github.com/openshift/sippy/pkg/db/infrafailure"
	"github.com/openshift/sippy/pkg/db/models"
	"github.com/openshift/sippy/pkg/db/models/jobrunscan"
	"github.com/openshift/sippy/pkg/db/query"
	"github.com/openshift/sippy/pkg/util"
	log "github.com/sirupsen/logrus"
	"google.golang.org/api/iterator"
	"gorm.io/gorm"
)

const (
	reEvalSourceTool = "sippy-api-reevaluate"
	maxJobRunsPerReq = 10000
)

// ReEvalStatus indicates the outcome of re-evaluating symptoms for a single job run.
type ReEvalStatus string

const (
	ReEvalSuccess      ReEvalStatus = "success"
	ReEvalMissingError ReEvalStatus = "missing_error"
	ReEvalEvalError    ReEvalStatus = "eval_error"
	ReEvalRewriteError ReEvalStatus = "rewrite_error"
)

// ReEvaluationResult reports what happened for a single job run.
type ReEvaluationResult struct {
	ProwJobBuildID      string            `json:"prow_job_build_id"`
	Status              ReEvalStatus      `json:"status"`
	SymptomsEvaluated   int               `json:"symptoms_evaluated,omitempty"`
	SymptomsMatched     []string          `json:"symptoms_matched,omitempty"`
	LabelsApplied       []string          `json:"labels_applied,omitempty"`
	BQEntriesWritten    int               `json:"bq_entries_written,omitempty"`
	GCSArtifactsWritten int               `json:"gcs_artifacts_written,omitempty"`
	PostgresUpdated     bool              `json:"postgres_updated,omitempty"`
	Error               string            `json:"error,omitempty"`
	Links               map[string]string `json:"links,omitempty"`
}

// ReEvaluationResponse wraps the results with HATEOAS links.
type ReEvaluationResponse struct {
	Results []ReEvaluationResult `json:"results"`
	Links   map[string]string    `json:"links"`
}

// InjectReEvalHATEOASLinks populates HATEOAS links on the response and each result.
func InjectReEvalHATEOASLinks(resp *ReEvaluationResponse, baseURL string) {
	resp.Links = map[string]string{
		"self": baseURL + "/api/jobs/runs/reevaluate",
	}
	for i := range resp.Results {
		r := &resp.Results[i]
		if r.Links == nil {
			continue
		}
		for k, v := range r.Links {
			if k == "job_run" {
				continue // already absolute URL
			}
			// symptom links need the base URL prefix
			if strings.HasPrefix(k, "symptom:") {
				r.Links[k] = baseURL + v
			}
		}
	}
}

// symptomCache holds a concurrency-safe snapshot of active symptoms for the
// daemon's async batch processing.
type symptomCache struct {
	mu       sync.RWMutex
	symptoms []jobrunscan.Symptom
	hash     string
	loaded   bool
}

// ReEvaluator re-runs symptom detection against job artifacts and updates BQ, GCS, and PostgreSQL.
type ReEvaluator struct {
	bqClient    *bqclient.Client
	gcsClient   *storage.Client
	gcsBucket   string // fallback when the job has no stored bucket and the URL does not name one
	db          *db.DB
	cache       cache.Cache
	artifactMgr *jobartifacts.Manager
	symptoms    symptomCache
}

// NewReEvaluator creates a ReEvaluator with the given clients.
func NewReEvaluator(bqClient *bqclient.Client, gcsClient *storage.Client, gcsBucket string, dbc *db.DB, cacheClient cache.Cache, artifactMgr *jobartifacts.Manager) *ReEvaluator {
	return &ReEvaluator{
		bqClient:    bqClient,
		gcsClient:   gcsClient,
		gcsBucket:   gcsBucket,
		db:          dbc,
		cache:       cacheClient,
		artifactMgr: artifactMgr,
	}
}

// symptomMatch records that a symptom matched a file/text in a job run.
type symptomMatch struct {
	symptom   jobrunscan.Symptom
	fileMatch string // path relative to bucket root
	textMatch string // first matched line (empty for "none" matcher)
}

// loadActiveSymptoms fetches all symptom definitions with implemented matcher types.
func (r *ReEvaluator) loadActiveSymptoms(ctx context.Context) ([]jobrunscan.Symptom, error) {
	var all []jobrunscan.Symptom
	res := r.db.DB.WithContext(ctx).Order("id").Find(&all)
	if res.Error != nil {
		return nil, res.Error
	}
	return filterRelevantSymptoms(all), nil
}

// RefreshSymptomCache loads active symptoms from the database, caches them, and
// computes a SHA-256 hash of the sorted symptom IDs. The hash is included in
// per-item River job args so that deduplication is scoped to the current symptom
// state: if symptoms change between batches, the new hash defeats deduplication.
func (r *ReEvaluator) RefreshSymptomCache(ctx context.Context) (string, error) {
	symptoms, err := r.loadActiveSymptoms(ctx)
	if err != nil {
		return "", fmt.Errorf("refreshing symptom cache: %w", err)
	}
	hash := computeSymptomHash(symptoms)

	r.symptoms.mu.Lock()
	r.symptoms.symptoms = symptoms
	r.symptoms.hash = hash
	r.symptoms.loaded = true
	r.symptoms.mu.Unlock()

	log.WithFields(log.Fields{
		"symptoms": len(symptoms),
		"hash":     hash[:12],
	}).Info("symptom reEval: refreshed symptom cache")
	return hash, nil
}

// ErrPermanent wraps errors that should not be retried by River.
var ErrPermanent = errors.New("permanent failure")

// ReEvaluateRunSymptoms re-evaluates a single job run using cached symptoms.
// Returns the evaluation result alongside any error that triggers River retries.
// Permanent failures (e.g. missing job run) are wrapped with ErrPermanent so
// the River worker can cancel instead of retrying.
func (r *ReEvaluator) ReEvaluateRunSymptoms(ctx context.Context, prowJobBuildID string, dryRun bool) (*ReEvaluationResult, error) {
	r.symptoms.mu.RLock()
	symptoms := r.symptoms.symptoms
	loaded := r.symptoms.loaded
	r.symptoms.mu.RUnlock()

	if !loaded {
		return nil, fmt.Errorf("symptom cache not initialized; RefreshSymptomCache must be called first")
	}
	if len(symptoms) == 0 {
		log.Warn("symptom reEval: no active symptoms after filtering; nothing to evaluate")
		return &ReEvaluationResult{ProwJobBuildID: prowJobBuildID, Status: ReEvalSuccess}, nil
	}

	result := r.reEvaluateOne(ctx, prowJobBuildID, symptoms, dryRun)
	switch result.Status {
	case ReEvalSuccess:
		return &result, nil
	case ReEvalMissingError:
		return &result, fmt.Errorf("%w: %s", ErrPermanent, result.Error)
	default:
		return &result, fmt.Errorf("re-evaluation of %s failed (%s): %s", prowJobBuildID, result.Status, result.Error)
	}
}

// symptomHashEntry pairs a symptom ID with its UpdatedAt timestamp so that
// editing a symptom's content defeats deduplication even if the ID is unchanged.
type symptomHashEntry struct {
	ID        string `json:"id"`
	UpdatedAt int64  `json:"updated_at"`
}

// computeSymptomHash produces a deterministic SHA-256 hex digest from sorted
// symptom IDs and their UpdatedAt timestamps. The hash changes when symptoms
// are added, removed, renamed, or modified.
func computeSymptomHash(symptoms []jobrunscan.Symptom) string {
	entries := make([]symptomHashEntry, len(symptoms))
	for i, s := range symptoms {
		entries[i] = symptomHashEntry{ID: s.ID, UpdatedAt: s.UpdatedAt.UnixMicro()}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	data, _ := json.Marshal(entries)
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

// filterRelevantSymptoms returns only symptoms with labels and implemented matcher types (string, regex, none).
func filterRelevantSymptoms(symptoms []jobrunscan.Symptom) []jobrunscan.Symptom {
	var filtered []jobrunscan.Symptom
	for _, s := range symptoms {
		if len(s.LabelIDs) == 0 {
			continue // no value in matching symptoms that don't apply labels
		}
		switch s.MatcherType {
		case jobrunscan.MatcherTypeString, jobrunscan.MatcherTypeRegex, jobrunscan.MatcherTypeFile:
			filtered = append(filtered, s)
		case jobrunscan.MatcherTypeCEL:
			log.WithFields(log.Fields{"symptom": s.ID, "matcherType": s.MatcherType}).Warn("symptom reEval: skipping symptom with unimplemented matcher_type (TRT-2466)")
		default:
			log.WithFields(log.Fields{"symptom": s.ID, "matcherType": s.MatcherType}).Warn("symptom reEval: skipping symptom with unknown matcher_type")
		}
	}
	return filtered
}

// reEvaluateOne processes a single job run through all symptoms.
func (r *ReEvaluator) reEvaluateOne(ctx context.Context, buildID string, symptoms []jobrunscan.Symptom, dryRun bool) ReEvaluationResult {
	result := ReEvaluationResult{
		ProwJobBuildID:    buildID,
		SymptomsEvaluated: len(symptoms),
	}

	jobRunID, err := strconv.ParseInt(buildID, 10, 64)
	if err != nil {
		result.Status = ReEvalEvalError
		result.Error = fmt.Sprintf("invalid build ID %q: %v", buildID, err)
		return result
	}

	partKeys, err := query.LookupProwJobRunPartitionKeys(ctx, r.db.DB, jobRunID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			result.Status = ReEvalMissingError
			result.Error = fmt.Sprintf("no job run %q found in the DB", buildID)
		} else {
			result.Status = ReEvalEvalError
			result.Error = fmt.Sprintf("looking up partition keys for job run %s: %v", buildID, err)
		}
		return result
	}

	jobRunModel := new(models.ProwJobRun)
	res := r.db.DB.WithContext(ctx).Where("prow_job_release = ? AND timestamp = ?", partKeys.ProwJobRelease, partKeys.Timestamp).
		Take(jobRunModel, jobRunID)
	if res.Error != nil {
		if errors.Is(res.Error, gorm.ErrRecordNotFound) {
			result.Status = ReEvalMissingError
			result.Error = fmt.Sprintf("job run %q not found (after partition lookup succeeded)", buildID)
		} else {
			result.Status = ReEvalEvalError
			result.Error = fmt.Sprintf("looking up job run %s: %v", buildID, res.Error)
		}

		return result
	}

	matches, err := r.evaluateSymptoms(ctx, jobRunModel, symptoms)
	if err != nil {
		result.Error = err.Error()
		result.Status = ReEvalEvalError
		if errors.Is(err, errJobRunMissing) {
			result.Status = ReEvalMissingError
		}
		return result
	}
	result.SymptomsMatched = uniqueSymptomsMatched(matches)

	result.Links = map[string]string{"job_run": jobRunModel.URL}
	for _, m := range matches {
		result.Links["symptom:"+m.symptom.ID] = "/api/jobs/symptoms/" + m.symptom.ID
	}

	// Compute the label set from matches
	bqLabels, bucketLabels, err := r.buildOutputs(ctx, matches, buildID, jobRunModel)
	if err != nil {
		result.Status = ReEvalEvalError
		result.Error = err.Error()
		return result
	}
	result.LabelsApplied = uniqueLabels(bqLabels)

	if dryRun {
		log.WithFields(log.Fields{
			"buildID":      buildID,
			"matched":      len(result.SymptomsMatched),
			"bqLabels":     len(bqLabels),
			"gcsArtifacts": len(bucketLabels),
		}).Info("symptom re-evaluation dry run")
		result.Status = ReEvalSuccess
		return result
	}

	// Clear existing symptom-originated data, then write new results
	if err := r.clearAndWrite(ctx, buildID, jobRunModel, bqLabels, bucketLabels); err != nil {
		result.Status = ReEvalRewriteError
		result.Error = err.Error()
		return result
	}

	result.BQEntriesWritten = len(bqLabels)
	result.GCSArtifactsWritten = len(bucketLabels)

	// Update PostgreSQL labels
	if err := r.updatePostgresLabels(ctx, buildID, jobRunModel, bqLabels); err != nil {
		result.Status = ReEvalRewriteError
		result.Error = fmt.Sprintf("postgres update failed: %v", err)
		return result
	}
	result.PostgresUpdated = true

	result.Status = ReEvalSuccess
	return result
}

var errJobRunMissing = fmt.Errorf("job run not found in bucket")

// evaluateSymptoms runs one artifact query per symptom for the given job run.
func (r *ReEvaluator) evaluateSymptoms(ctx context.Context, jobRun *models.ProwJobRun, symptoms []jobrunscan.Symptom) ([]symptomMatch, error) {

	mgr := r.artifactMgr
	q := &jobartifacts.JobArtifactQuery{
		GcsClient: r.gcsClient,
		DbClient:  r.db,
		JobRunIDs: []int64{int64(jobRun.ID)}, //nolint:gosec // G115: id is a PostgreSQL serial, always within int64 range
	}

	// check whether the job has been pruned or is otherwise missing before expecting to find symptoms
	q.PathGlob = "finished.json" // should be present in any prow job
	if pruneTest := mgr.Query(ctx, q); len(pruneTest.Errors) > 0 {
		return nil, fmt.Errorf("testing for job %d presence in bucket: %q", jobRun.ID, pruneTest.Errors[0].Error)
	} else if len(pruneTest.JobRuns) < 1 || len(pruneTest.JobRuns[0].Artifacts) < 1 {
		return nil, errJobRunMissing
	}

	var matches []symptomMatch
	for _, symptom := range symptoms {
		q.PathGlob = symptom.FilePattern
		var err error
		if q.ContentMatcher, err = ContentMatcherForSymptom(symptom.SymptomContent); err != nil {
			log.WithError(err).WithField("symptom", symptom.ID).Warn("symptom reEval: skipping symptom due to matcher error")
			continue
		}

		queryResult := mgr.Query(ctx, q)
		for _, jr := range queryResult.JobRuns {
			for _, a := range jr.Artifacts {
				if a.Error != "" || a.TimedOut {
					continue
				}
				matched := false
				textMatch := ""
				if q.ContentMatcher == nil {
					// "none" matcher: file existence is a match
					matched = true
				} else if text, ok := a.Matched(); ok {
					matched = true
					textMatch = strings.TrimRight(text, "\n")
				}
				if matched {
					matches = append(matches, symptomMatch{
						symptom:   symptom,
						fileMatch: a.ArtifactPath,
						textMatch: textMatch,
					})
				}
			}
		}

		for _, qErr := range queryResult.Errors {
			if qErr.TimedOut {
				return nil, fmt.Errorf("artifact scan timed out for symptom %q", symptom.ID)
			}
			return nil, fmt.Errorf("artifact scan error for symptom %q: %s", symptom.ID, qErr.Error)
		}
	}

	return matches, nil
}

// ContentMatcherForSymptom creates the appropriate ContentMatcher for a symptom definition.
// Returns nil for file-existence-only matcher types (no content matching needed).
func ContentMatcherForSymptom(symptom jobrunscan.SymptomContent) (jobartifacts.ContentMatcher, error) {
	switch symptom.MatcherType {
	case jobrunscan.MatcherTypeString:
		return jobartifacts.NewStringMatcher(symptom.MatchString, 0, 0, 1), nil
	case jobrunscan.MatcherTypeRegex:
		re, err := regexp.Compile(symptom.MatchString)
		if err != nil {
			return nil, fmt.Errorf("invalid regex for symptom %q: %w", symptom.ID, err)
		}
		return jobartifacts.NewRegexMatcher(re, 0, 0, 1), nil
	case jobrunscan.MatcherTypeFile:
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported matcher type %q for symptom %q", symptom.MatcherType, symptom.ID)
	}
}

// buildOutputs creates the BQ labels and GCS bucket labels from symptom matches.
func (r *ReEvaluator) buildOutputs(ctx context.Context, matches []symptomMatch, buildID string, jobRun *models.ProwJobRun) ([]models.JobRunLabel, []jobrunannotator.JobRunBucketLabel, error) {
	now := civil.DateTimeOf(time.Now())
	startTime := civil.DateTimeOf(jobRun.Timestamp)
	jobRunPath := jobRunPathFromURL(jobRun.URL)

	var bqLabels []models.JobRunLabel
	var bucketLabels []jobrunannotator.JobRunBucketLabel

	labelDefs, err := r.loadLabelDefinitions(ctx, matches)
	if err != nil {
		return nil, nil, fmt.Errorf("loading label definitions: %w", err)
	}

	for _, m := range matches {
		for _, labelID := range m.symptom.LabelIDs {
			bqLabels = append(bqLabels, models.JobRunLabel{
				ID:         buildID,
				StartTime:  startTime,
				Label:      labelID,
				SourceTool: reEvalSourceTool,
				SymptomID:  m.symptom.ID,
				CreatedAt:  now,
				UpdatedAt:  now,
			})

			labelContent := jobrunscan.LabelContent{ID: labelID}
			if def, ok := labelDefs[labelID]; ok {
				labelContent = def
			}
			bucketLabels = append(bucketLabels, jobrunannotator.JobRunBucketLabel{
				Symptom:    m.symptom.SymptomContent,
				Label:      labelContent,
				FileMatch:  m.fileMatch,
				TextMatch:  m.textMatch,
				Bucket:     util.ResolveGCSBucket(jobRun.GCSBucket, jobRun.URL, r.gcsBucket),
				JobRunPath: jobRunPath,
			})
		}
	}

	return bqLabels, bucketLabels, nil
}

// loadLabelDefinitions fetches label content for the labels referenced by matched symptoms.
func (r *ReEvaluator) loadLabelDefinitions(ctx context.Context, matches []symptomMatch) (map[string]jobrunscan.LabelContent, error) {
	ids := sets.New[string]()
	for _, m := range matches {
		ids.Insert(m.symptom.LabelIDs...)
	}
	if ids.Len() == 0 || r.db == nil {
		return nil, nil
	}

	var labels []jobrunscan.Label
	if err := r.db.DB.WithContext(ctx).Where("id IN ?", ids.UnsortedList()).Find(&labels).Error; err != nil {
		return nil, fmt.Errorf("querying label definitions for %v: %w", ids.UnsortedList(), err)
	}

	result := make(map[string]jobrunscan.LabelContent, len(labels))
	for _, l := range labels {
		result[l.ID] = l.LabelContent
	}
	return result, nil
}

// clearAndWrite clears existing symptom-originated data in BQ and GCS, then writes new results.
func (r *ReEvaluator) clearAndWrite(ctx context.Context, buildID string, jobRun *models.ProwJobRun,
	bqLabels []models.JobRunLabel, bucketLabels []jobrunannotator.JobRunBucketLabel) error {

	// Clear BQ
	if err := r.clearBQLabels(ctx, buildID, jobRun.Timestamp); err != nil {
		return fmt.Errorf("clearing BQ labels: %w", err)
	}

	// Clear GCS
	jobRunPath := jobRunPathFromURL(jobRun.URL)
	gcsBucket := util.ResolveGCSBucket(jobRun.GCSBucket, jobRun.URL, r.gcsBucket)
	if jobRunPath != "" && gcsBucket != "" {
		if err := r.clearGCSLabels(ctx, gcsBucket, jobRunPath); err != nil {
			return fmt.Errorf("clearing GCS labels: %w", err)
		}
	}

	// Write BQ
	if len(bqLabels) > 0 {
		if err := jobrunannotator.BulkInsertJobRunLabels(ctx, r.bqClient.BQ, r.bqClient.Dataset, "job_labels", bqLabels, 500); err != nil {
			return fmt.Errorf("writing BQ labels: %w", err)
		}
	}

	// Write GCS
	for _, bl := range bucketLabels {
		if err := bl.WriteJSONToBucket(ctx, r.gcsClient); err != nil {
			return fmt.Errorf("writing GCS label artifact: %w", err)
		}
	}

	// Write HTML summary
	if len(bucketLabels) > 0 && jobRunPath != "" && gcsBucket != "" {
		bucket := r.gcsClient.Bucket(gcsBucket)
		if _, err := jobrunannotator.WriteHTMLSummaryToBucket(ctx, bucket, jobRunPath); err != nil {
			return fmt.Errorf("writing GCS HTML summary: %w", err)
		}
	}

	return nil
}

// clearBQLabels deletes existing symptom-originated labels from BQ for the given build ID.
func (r *ReEvaluator) clearBQLabels(ctx context.Context, buildID string, startTime time.Time) error {
	table := fmt.Sprintf("`%s.job_labels`", r.bqClient.Dataset)
	queryStr := fmt.Sprintf(
		`DELETE FROM %s
		WHERE prowjob_build_id = @buildID
		AND symptom_id IS NOT NULL AND symptom_id != ''
		AND DATE(prowjob_start) = @startDate`,
		table)

	q := r.bqClient.Query(ctx, bqlabel.JobRunLabelsReEvaluateDelete, queryStr)
	q.Parameters = []bigquery.QueryParameter{
		{Name: "buildID", Value: buildID},
		{Name: "startDate", Value: civil.DateOf(startTime.UTC())},
	}
	_, err := q.Read(ctx)
	if err != nil {
		if strings.Contains(err.Error(), "streaming buffer") {
			log.WithError(err).WithField("buildID", buildID).Warn("symptom reEval: BQ delete hit streaming buffer, skipping")
			return nil
		}
		return fmt.Errorf("BQ delete for %s: %w", buildID, err)
	}
	log.WithField("buildID", buildID).Debug("symptom reEval: cleared BQ symptom labels")
	return nil
}

// clearGCSLabels removes all existing label JSON files and the HTML summary from GCS.
func (r *ReEvaluator) clearGCSLabels(ctx context.Context, gcsBucket, jobRunPath string) error {
	bucket := r.gcsClient.Bucket(gcsBucket)
	labelDir := jobRunPath + jobrunannotator.BucketLabelsPrefix

	it := bucket.Objects(ctx, &storage.Query{
		Prefix: labelDir,
	})

	for {
		attrs, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return fmt.Errorf("listing GCS label objects: %w", err)
		}
		if err := bucket.Object(attrs.Name).Delete(ctx); err != nil && err != storage.ErrObjectNotExist {
			return fmt.Errorf("deleting GCS object %s: %w", attrs.Name, err)
		}
	}
	log.WithField("jobRunPath", jobRunPath).Debug("symptom reEval: cleared GCS label artifacts")
	return nil
}

// updatePostgresLabels updates the labels array on prow_job_runs (and
// release_job_runs if applicable) with the merged label set.
//
// For prow_job_runs the InfraFailure label is coupled to the summary-table
// subtraction (see pkg/db/infrafailure): whenever the merged set carries
// InfraFailure, the subtraction is performed inline via SubtractNewInfraFailure
// (idempotent) inside the same row-locked transaction that replaces the labels
// array. If PostgreSQL already carries InfraFailure but the merged set does not
// (for example the BQ labels were cleared after RecordInfraFailure had already
// applied it), the label is re-appended so the full-array replace does not
// clobber it and break the "InfraFailure label in PostgreSQL == subtraction
// done" invariant. release_job_runs is not coupled to the subtraction, so it
// receives the merged set as-is.
func (r *ReEvaluator) updatePostgresLabels(ctx context.Context, buildID string, jobRun *models.ProwJobRun, newBQLabels []models.JobRunLabel) error {
	// Query BQ for existing non-symptom labels for this build ID
	manualLabels, err := r.queryNonSymptomLabels(ctx, buildID, jobRun.Timestamp)
	if err != nil {
		log.WithError(err).WithField("buildID", buildID).Warn("symptom reEval: could not query non-symptom labels from BQ, using existing PG labels as fallback")
		// Fallback: keep existing labels that aren't from symptoms
		// We can't distinguish these in PG alone, so keep all existing labels
		manualLabels = jobRun.Labels
	}

	// Merge manual labels with new symptom labels
	merged := mergeLabels(manualLabels, newBQLabels)

	// The InfraFailure label in prow_job_runs is coupled to the summary-table
	// subtraction (see pkg/db/infrafailure). Serialize the label read and the
	// full-array-replace write against RecordInfraFailure by running both inside
	// a single transaction that first takes a row lock (SELECT ... FOR UPDATE) on
	// the prow_job_runs row. RecordInfraFailure acquires the same row lock via
	// its conditional UPDATE, so the lock forces the two paths to run one after
	// the other and keeps the "InfraFailure label in PostgreSQL == subtraction
	// done" invariant intact.
	mergedHasInfraFailure := slices.Contains(merged, infrafailure.LabelInfraFailure)
	prowJobRunLabels := merged
	if err := r.db.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Read (and lock) the current labels from the row so we can preserve an
		// InfraFailure that RecordInfraFailure already applied.
		var currentRun models.ProwJobRun
		if err := query.ScanAll(tx.Raw(
			"SELECT labels FROM prow_job_runs WHERE id = ? AND prow_job_release = ? AND timestamp = ? FOR UPDATE",
			jobRun.ID, jobRun.ProwJobRelease, jobRun.Timestamp), &currentRun); err != nil {
			return fmt.Errorf("locking prow_job_runs row for build %s: %w", buildID, err)
		}

		if mergedHasInfraFailure {
			// The merged set applies InfraFailure: perform the coupled summary
			// subtraction now (idempotent -- a no-op if the row already carries
			// the label). The label itself is written by the full-array replace
			// below, so the merged set is used as-is.
			if err := infrafailure.SubtractNewInfraFailure(tx, int64(jobRun.ID), query.ProwJobRunPartitionKeys{ //nolint:gosec // G115: prow_job_runs.id is a PostgreSQL serial, always within int64 range
				ProwJobRelease: jobRun.ProwJobRelease,
				Timestamp:      jobRun.Timestamp,
			}); err != nil {
				return fmt.Errorf("subtracting infra-failure summaries for build %s: %w", buildID, err)
			}
		} else if slices.Contains(currentRun.Labels, infrafailure.LabelInfraFailure) {
			// PostgreSQL already carries InfraFailure but the merged set does not
			// (its subtraction was done by RecordInfraFailure): preserve the
			// label so the full-array replace does not clobber it and break the
			// invariant.
			prowJobRunLabels = append(prowJobRunLabels, infrafailure.LabelInfraFailure)
		}

		if err := tx.Model(&models.ProwJobRun{}).
			Where("id = ? AND prow_job_release = ? AND timestamp = ?", jobRun.ID, jobRun.ProwJobRelease, jobRun.Timestamp).
			Update("labels", pq.StringArray(prowJobRunLabels)).Error; err != nil {
			return fmt.Errorf("updating prow_job_runs.labels: %w", err)
		}

		// A label change can move a run into or out of GA eligibility (InfraFailure),
		// so mark an already-built snapshot stale in the same transaction.
		if !sets.New(currentRun.Labels...).Equal(sets.New(prowJobRunLabels...)) {
			if err := db.MarkGASnapshotDirtyForRun(tx, jobRun.ProwJobRelease, jobRun.Timestamp); err != nil {
				return fmt.Errorf("marking GA snapshot dirty after label change for build %s: %w", buildID, err)
			}
		}

		// Mirror the merged labels onto release_job_runs when this job run has a
		// release row. Unlike prow_job_runs, release_job_runs is not coupled to the
		// summary-table subtraction, so the merged set is written as-is. It shares
		// the transaction so a cancellation cannot leave the two tables with
		// different labels. Select only the primary key: it is all the label
		// update needs.
		var releaseJobRun models.ReleaseJobRun
		if err := tx.Select("id").Where("prow_job_run_id = ?", jobRun.ID).First(&releaseJobRun).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return fmt.Errorf("looking up release_job_runs for build %s: %w", buildID, err)
			}
			return nil
		}
		if err := tx.Model(&releaseJobRun).Update("labels", pq.StringArray(merged)).Error; err != nil {
			return fmt.Errorf("updating release_job_runs.labels: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	log.WithFields(log.Fields{"buildID": buildID, "labels": pq.StringArray(prowJobRunLabels)}).Debug("symptom reEval: updated PostgreSQL labels")
	return nil
}

// queryNonSymptomLabels queries BQ for labels that were NOT applied by symptom detection.
func (r *ReEvaluator) queryNonSymptomLabels(ctx context.Context, buildID string, startTime time.Time) ([]string, error) {
	table := fmt.Sprintf("`%s.job_labels`", r.bqClient.Dataset)
	queryStr := fmt.Sprintf(
		`SELECT DISTINCT label FROM %s
		WHERE prowjob_build_id = @buildID
		AND (symptom_id IS NULL OR symptom_id = '')
		AND DATE(prowjob_start) = @startDate`,
		table)

	q := r.bqClient.Query(ctx, bqlabel.JobRunLabelsReEvaluate, queryStr)
	q.Parameters = []bigquery.QueryParameter{
		{Name: "buildID", Value: buildID},
		{Name: "startDate", Value: civil.DateOf(startTime.UTC())},
	}
	it, err := q.Read(ctx)
	if err != nil {
		return nil, err
	}

	var labels []string
	for {
		var row struct {
			Label string `bigquery:"label"`
		}
		if err := it.Next(&row); err != nil {
			if err == iterator.Done {
				break
			}
			return labels, err
		}
		labels = append(labels, row.Label)
	}
	return labels, nil
}

// mergeLabels combines manual labels with newly applied symptom labels, deduplicating.
func mergeLabels(manualLabels []string, bqLabels []models.JobRunLabel) []string {
	merged := sets.New[string](manualLabels...)
	for _, bl := range bqLabels {
		merged.Insert(bl.Label)
	}
	return merged.UnsortedList()
}

// jobRunPathFromURL extracts the GCS object prefix from a ProwJobRun URL.
func jobRunPathFromURL(url string) string {
	return util.GCSObjectPrefixFromURL(url)
}

// uniqueSymptomsMatched returns the sorted distinct symptom IDs from the matches.
func uniqueSymptomsMatched(matches []symptomMatch) []string {
	s := sets.New[string]()
	for _, m := range matches {
		s.Insert(m.symptom.ID)
	}
	return s.UnsortedList()
}

// uniqueLabels returns the unique label IDs from a set of BQ labels.
func uniqueLabels(labels []models.JobRunLabel) []string {
	s := sets.New[string]()
	for _, l := range labels {
		s.Insert(l.Label)
	}
	return s.UnsortedList()
}

// ValidateReEvalRequest validates and deduplicates the re-evaluation request
// parameters, returning the deduplicated list or an error.
func ValidateReEvalRequest(prowJobBuildIDs []string) ([]string, error) {
	if len(prowJobBuildIDs) == 0 {
		return nil, fmt.Errorf("prow_job_build_ids is required")
	}

	deduped := sets.New[string](prowJobBuildIDs...).UnsortedList()

	if len(deduped) > maxJobRunsPerReq {
		return nil, fmt.Errorf("maximum %d job runs per request (after dedup: %d)", maxJobRunsPerReq, len(deduped))
	}
	for _, id := range deduped {
		if _, err := strconv.ParseInt(id, 10, 64); err != nil {
			return nil, fmt.Errorf("invalid prow_job_build_id %q: must be a numeric string", id)
		}
	}
	return deduped, nil
}
