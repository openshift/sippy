export const VIEW = '5.0-main'
export const PREVIOUS_RELEASE = '4.21'
export const BASE_RELEASE = '4.22'
export const SAMPLE_RELEASE = '5.0'
export const ALT_SAMPLE_RELEASE = '5.1'
export const COMPONENT = 'Networking'
export const OTHER_COMPONENT = 'Storage'
export const ALT_COMPONENT = 'Console'
export const CAPABILITY = 'sdn'
export const TEST_ID = 'test-sdn-pod-network'
export const TEST_NAME = 'should maintain pod network'
export const TEST_SUITE = 'openshift-tests'
export const REGRESSION_ID = 101
export const SECOND_REGRESSION_ID = 102
export const THIRD_REGRESSION_ID = 103
export const SEEDED_TRIAGE_ID = 7
export const KEPT_TEST_NAME = 'should keep routes'
export const KEPT_TEST_ID = 'test-sdn-routes'
export const FIXED_TEST_NAME = 'should recover after a flake'
export const FIXED_TEST_ID = 'test-sdn-flake'
export const VIEW_BASE_START = '2026-05-01T00:00:00Z'
export const VIEW_BASE_END = '2026-06-01T00:00:00Z'
export const VIEW_SAMPLE_START = '2026-10-19T00:00:00Z'
export const VIEW_SAMPLE_END = '2026-10-26T00:00:00Z'
export const FAILED_RUN_ID = '9001'
export const PASSED_RUN_ID = '9002'
export const JIRA_URL = 'https://redhat.atlassian.net/browse/TRT-2631'
export const COLUMN_VARIANTS = { Platform: 'aws', Architecture: 'amd64' }
// formColumnName joins variant keys in this order for data-testid values.
export const COLUMN_NAME = Object.keys(COLUMN_VARIANTS)
  .map((key) => `${key}:${COLUMN_VARIANTS[key]}`)
  .join(' ')

export const GENERATED_AT = '2026-10-26T12:00:00Z'
export const PINNED_DATE = '2026-10-26T00:00:00Z'
const statsStart = '2026-10-19T00:00:00Z'
const statsEnd = '2026-10-26T00:00:00Z'
const lastFailure = '2026-10-25T00:00:00Z'
const regressionOpened = '2026-10-21T00:00:00Z'

export function releaseCatalog() {
  return {
    releases: [BASE_RELEASE, SAMPLE_RELEASE, ALT_SAMPLE_RELEASE],
    ga_dates: { [BASE_RELEASE]: '2026-06-01' },
    dates: {},
    last_updated: GENERATED_AT,
    release_attrs: {
      [BASE_RELEASE]: {
        name: BASE_RELEASE,
        ga: '2026-06-01',
        previous_release: PREVIOUS_RELEASE,
        capabilities: { componentReadiness: true },
      },
      [SAMPLE_RELEASE]: {
        name: SAMPLE_RELEASE,
        previous_release: BASE_RELEASE,
        capabilities: { componentReadiness: true },
      },
      [ALT_SAMPLE_RELEASE]: {
        name: ALT_SAMPLE_RELEASE,
        previous_release: SAMPLE_RELEASE,
        capabilities: { componentReadiness: true },
      },
    },
  }
}

export function views() {
  return [
    {
      name: VIEW,
      base_release: {
        release: BASE_RELEASE,
        start: VIEW_BASE_START,
        end: VIEW_BASE_END,
      },
      sample_release: {
        release: SAMPLE_RELEASE,
        start: VIEW_SAMPLE_START,
        end: VIEW_SAMPLE_END,
      },
      test_id_options: {},
      test_filters: {},
      variant_options: {
        column_group_by: { Platform: {}, Architecture: {} },
        db_group_by: { Platform: {}, Architecture: {} },
        include_variants: {
          Platform: ['aws'],
          Architecture: ['amd64'],
        },
      },
      advanced_options: {
        minimum_failure: 3,
        confidence: 95,
        pity_factor: 5,
        pass_rate_required_new_tests: 0,
        pass_rate_required_all_tests: 0,
        ignore_missing: false,
        ignore_disruption: true,
        flake_as_failure: false,
        include_multi_release_analysis: false,
      },
      metrics: { enabled: false },
      regression_tracking: { enabled: true },
      automate_jira: { enabled: false },
      prime_cache: { enabled: false },
    },
  ]
}

function testDetailsQuery(testId, component) {
  const params = new URLSearchParams()
  params.set('view', VIEW)
  params.set('testId', testId)
  params.set('component', component)
  params.set('capability', CAPABILITY)
  params.set('baseRelease', BASE_RELEASE)
  params.set('sampleRelease', SAMPLE_RELEASE)
  params.set('baseStartTime', VIEW_BASE_START)
  params.set('baseEndTime', VIEW_BASE_END)
  params.set('sampleStartTime', VIEW_SAMPLE_START)
  params.set('sampleEndTime', VIEW_SAMPLE_END)
  params.append('includeVariant', 'Platform:aws')
  params.append('includeVariant', 'Architecture:amd64')
  params.set('columnGroupBy', 'Architecture,Platform')
  return `/api/component_readiness/test_details?${params.toString()}`
}

export function regressedTest(id = REGRESSION_ID, overrides = {}) {
  const testId = overrides.test_id || TEST_ID
  const component = overrides.component || COMPONENT
  const { regression, links, ...rest } = overrides
  return {
    component,
    capability: CAPABILITY,
    test_name: TEST_NAME,
    test_suite: TEST_SUITE,
    test_id: testId,
    status: -400,
    variants: COLUMN_VARIANTS,
    explanations: ['pass rate dropped from 99% to 80%'],
    last_failure: lastFailure,
    ...rest,
    regression: {
      id,
      opened: regressionOpened,
      ...regression,
    },
    links: links || {
      test_details: testDetailsQuery(testId, component),
    },
  }
}

function column(status, tests = []) {
  return {
    status,
    variants: COLUMN_VARIANTS,
    regressed_tests: tests,
  }
}

export function componentReport(component, status, tests = []) {
  return {
    generated_at: GENERATED_AT,
    rows: [
      {
        component,
        columns: [column(status, tests)],
      },
    ],
  }
}

export function mainReport() {
  return {
    generated_at: GENERATED_AT,
    warnings: [],
    rows: [
      {
        component: COMPONENT,
        columns: [column(-400, [regressedTest()])],
      },
      {
        component: OTHER_COMPONENT,
        columns: [column(0)],
      },
    ],
  }
}

function reportWithRows(rows) {
  return {
    generated_at: GENERATED_AT,
    warnings: [],
    rows,
  }
}

export function pairReport() {
  return reportWithRows([
    {
      component: COMPONENT,
      columns: [
        column(-400, [
          regressedTest(REGRESSION_ID),
          regressedTest(SECOND_REGRESSION_ID, {
            test_name: KEPT_TEST_NAME,
            test_id: KEPT_TEST_ID,
          }),
        ]),
      ],
    },
  ])
}

export function membershipReport() {
  return reportWithRows([
    {
      component: COMPONENT,
      columns: [
        column(-400, [
          regressedTest(REGRESSION_ID),
          regressedTest(SECOND_REGRESSION_ID, {
            test_name: KEPT_TEST_NAME,
            test_id: KEPT_TEST_ID,
          }),
          regressedTest(THIRD_REGRESSION_ID, {
            test_name: FIXED_TEST_NAME,
            test_id: FIXED_TEST_ID,
            status: -150,
          }),
        ]),
      ],
    },
  ])
}

export function pagedReport() {
  const rows = []
  for (let n = 1; n <= 11; n++) {
    const label = String(n).padStart(2, '0')
    const component = `Alpha ${label}`
    rows.push({
      component,
      columns: [
        column(-400, [
          regressedTest(200 + n, {
            component,
            test_name: `paged regression ${label}`,
            test_id: `paged-${label}`,
          }),
        ]),
      ],
    })
  }
  return reportWithRows(rows)
}

export function capabilitiesReport() {
  return {
    generated_at: GENERATED_AT,
    rows: [
      {
        component: COMPONENT,
        capability: CAPABILITY,
        columns: [column(-400, [regressedTest()])],
      },
    ],
  }
}

export function testsReport() {
  return {
    generated_at: GENERATED_AT,
    rows: [
      {
        component: COMPONENT,
        capability: CAPABILITY,
        test_id: TEST_ID,
        test_name: TEST_NAME,
        test_suite: TEST_SUITE,
        columns: [column(-400, [regressedTest()])],
      },
    ],
  }
}

function releaseStats(release, failures, successes) {
  return {
    release,
    Start: statsStart,
    End: statsEnd,
    success_count: successes,
    failure_count: failures,
    flake_count: 1,
    success_rate: failures === 0 ? 0.99 : 0.8,
  }
}

export function testDetailsReport(options = {}) {
  const analyses = [
    {
      status: -400,
      comparison: 'fisher_exact',
      explanations: ['pass rate dropped from 99% to 80%'],
      sample_stats: releaseStats(SAMPLE_RELEASE, 4, 80),
      base_stats: releaseStats(options.baseRelease || PREVIOUS_RELEASE, 0, 120),
      fisher_exact: 0.99,
      last_failure: lastFailure,
      regression: {
        id: REGRESSION_ID,
        opened: regressionOpened,
        triages: [],
      },
      job_stats: [
        {
          sample_job_name: 'periodic-ci-sample',
          base_job_name: 'periodic-ci-base',
          significant: true,
          sample_stats: releaseStats(SAMPLE_RELEASE, 4, 80),
          base_stats: releaseStats(BASE_RELEASE, 0, 120),
          sample_job_run_stats: [
            {
              job_url: `https://prow.example/view/${FAILED_RUN_ID}`,
              job_run_id: FAILED_RUN_ID,
              start_time: lastFailure,
              test_stats: {
                success_count: 0,
                failure_count: 1,
                flake_count: 0,
                success_rate: 0,
              },
              test_failures: 1,
            },
            {
              job_url: `https://prow.example/view/${PASSED_RUN_ID}`,
              job_run_id: PASSED_RUN_ID,
              start_time: '2026-10-24T00:00:00Z',
              test_stats: {
                success_count: 1,
                failure_count: 0,
                flake_count: 0,
                success_rate: 1,
              },
              test_failures: 0,
            },
          ],
          base_job_run_stats: options.basisFailure
            ? [
                {
                  job_url: `https://prow.example/view/${BASE_FAILED_RUN_ID}`,
                  job_run_id: BASE_FAILED_RUN_ID,
                  start_time: '2026-05-20T00:00:00Z',
                  test_stats: {
                    success_count: 0,
                    failure_count: 1,
                    flake_count: 0,
                    success_rate: 0,
                  },
                  test_failures: 1,
                },
              ]
            : [],
        },
      ],
    },
  ]
  if (options.historical) {
    analyses.push({
      status: 0,
      comparison: 'fisher_exact',
      explanations: ['historical basis did not regress'],
      sample_stats: releaseStats(SAMPLE_RELEASE, 4, 80),
      base_stats: releaseStats(BASE_RELEASE, 0, 120),
      job_stats: [],
    })
  }
  // A closed regression is no longer tracked, so its report carries no
  // regression, and its sample comes from the historical window the link
  // requests rather than the current October data.
  if (options.untracked) {
    delete analyses[0].regression
    analyses.forEach(useHistoricalSample)
  }
  const report = {
    component: COMPONENT,
    capability: CAPABILITY,
    test_id: TEST_ID,
    test_name: TEST_NAME,
    jira_component: 'Networking',
    jira_component_id: 1,
    lifecycle: options.lifecycle || 'informing',
    generated_at: GENERATED_AT,
    analyses,
  }
  if (options.stale) {
    report.links = {
      latest:
        '/api/component_readiness/test_details?testId=' +
        TEST_ID +
        '&component=' +
        COMPONENT,
    }
  }
  return report
}

// useHistoricalSample moves an analysis's sample statistics and runs into the
// historical window, ending with the recorded last failure, and dates its
// basis statistics with the basis window the historical link requests.
function useHistoricalSample(analysis) {
  const inSample = (stats) => ({
    ...stats,
    Start: HISTORICAL_SAMPLE_START,
    End: HISTORICAL_SAMPLE_END,
  })
  const inBasis = (stats) => ({
    ...stats,
    Start: HISTORICAL_BASE_START,
    End: HISTORICAL_BASE_END,
  })
  analysis.sample_stats = inSample(analysis.sample_stats)
  analysis.base_stats = inBasis(analysis.base_stats)
  if (analysis.last_failure) analysis.last_failure = HISTORICAL_LAST_FAILURE
  for (const jobStats of analysis.job_stats) {
    jobStats.sample_stats = inSample(jobStats.sample_stats)
    jobStats.base_stats = inBasis(jobStats.base_stats)
    for (const run of jobStats.sample_job_run_stats) {
      run.start_time =
        run.job_run_id === FAILED_RUN_ID
          ? HISTORICAL_LAST_FAILURE
          : HISTORICAL_PASSED_RUN
    }
  }
}

export const JOB_COVERAGE_JOB =
  'periodic-ci-openshift-release-main-broken-deploy'
export const JOB_COVERAGE_TEST_ID = `jobcoverage:unexplainedfailures:${JOB_COVERAGE_JOB}`
export const JOB_COVERAGE_TEST_NAME = `[job-coverage] ${JOB_COVERAGE_JOB} must pass or fail with tracked tests`
export const JOB_COVERAGE_COMPONENT = 'Test Framework'
export const JOB_COVERAGE_CAPABILITY = 'UnexplainedFailures'

// jobCoverageDetailsReport is a job coverage drill-down: the sample's runs are
// the evidence, and there is no basis to compare with.
export function jobCoverageDetailsReport() {
  const failedRun = (id, startTime) => ({
    job_url: `https://prow.example/view/${id}`,
    job_run_id: id,
    start_time: startTime,
    test_stats: {
      success_count: 0,
      failure_count: 1,
      flake_count: 0,
      success_rate: 0,
    },
    test_failures: 0,
  })
  const sampleStats = {
    ...releaseStats(SAMPLE_RELEASE, 3, 0),
    flake_count: 0,
    success_rate: 0,
  }
  return {
    component: JOB_COVERAGE_COMPONENT,
    capability: JOB_COVERAGE_CAPABILITY,
    test_id: JOB_COVERAGE_TEST_ID,
    test_name: JOB_COVERAGE_TEST_NAME,
    generated_at: GENERATED_AT,
    analyses: [
      {
        status: -500,
        comparison: 'job_coverage',
        explanations: [
          '3 of 3 run(s) failed without failing any test Component Readiness tracks, and none passed.',
        ],
        sample_stats: sampleStats,
        last_failure: lastFailure,
        job_stats: [
          {
            sample_job_name: JOB_COVERAGE_JOB,
            significant: false,
            sample_stats: sampleStats,
            sample_job_run_stats: [
              failedRun(FAILED_RUN_ID, lastFailure),
              failedRun('9003', '2026-10-24T00:00:00Z'),
              failedRun('9004', '2026-10-23T00:00:00Z'),
            ],
            base_job_run_stats: [],
          },
        ],
      },
    ],
  }
}

export function cancelledReport() {
  return {
    generated_at: GENERATED_AT,
    rows: [
      {
        component: 'Cancelled',
        columns: [column(0)],
      },
    ],
  }
}

export function triageRecord(overrides = {}) {
  const id = overrides.id || SEEDED_TRIAGE_ID
  return {
    id,
    url: overrides.url || JIRA_URL,
    type: overrides.type || 'product',
    description: overrides.description || 'pod network regression',
    created_at: GENERATED_AT,
    updated_at: GENERATED_AT,
    resolved: overrides.resolved || { Time: null, Valid: false },
    regressions: (
      overrides.regressions || [
        {
          id: REGRESSION_ID,
          test_name: TEST_NAME,
          opened: regressionOpened,
          variants: ['Platform:aws'],
        },
      ]
    ).map((regression) => ({
      last_failure: { Time: null, Valid: false },
      release: SAMPLE_RELEASE,
      ...regression,
    })),
    links: {
      self: `/api/component_readiness/triages/${id}`,
      audit_logs: `/api/component_readiness/triages/${id}/audit`,
      potential_matches: `/api/component_readiness/triages/${id}/matches`,
    },
  }
}

export const OTHER_VIEW = '5.0-other'
export const RESOLVED_TRIAGE_ID = 8
export const FAILED_FIX_TRIAGE_ID = 9
export const MISSING_TRIAGE_ID = 404
export const RESOLVED_TRIAGE_URL =
  'https://redhat.atlassian.net/browse/TRT-3001'
export const FAILED_FIX_TRIAGE_URL =
  'https://redhat.atlassian.net/browse/TRT-3002'
export const TRIAGE_RESOLVED_AT = '2026-10-23T00:00:00Z'
export const LABEL_ID = 'etcd-leader-timeout'
export const LABEL_TITLE = 'etcd leader timeout'
export const LABEL_BUG = 'OCPBUGS-70001'
export const LABELLED_RUN_URL = `https://prow.example/view/gs/test-platform-results/logs/periodic-ci-sample/${FAILED_RUN_ID}`
export const AUDIT_USER = 'developer@example.com'
export const MATCH_SIMILAR_ID = 301
export const MATCH_SIMILAR_NAME = 'should maintain pod network after upgrade'
export const MATCH_OVERLAP_ID = 302
export const MATCH_OVERLAP_NAME = 'should keep service endpoints'
export const MATCH_TRIAGED_ID = 303
export const MATCH_TRIAGED_NAME = 'should keep node network'
export const BASE_FAILED_RUN_ID = '8001'
export const ARTIFACT_PATH = 'build-log.txt'
export const ARTIFACT_MATCH_LINE = 'level=error msg="etcd leader changed"'
export const CREATED_LABEL_ID = 'created-label'
export const REEVALUATE_BATCH_ID = 'batch-0001'

// Same shape the triage API returns once regressions are expanded. A PUT only
// sends ids, so the mock looks members up here.
export function regressionCatalog() {
  const entries = [
    [REGRESSION_ID, TEST_NAME, regressionOpened],
    [SECOND_REGRESSION_ID, KEPT_TEST_NAME, '2026-10-22T00:00:00Z'],
    [MATCH_SIMILAR_ID, MATCH_SIMILAR_NAME, '2026-10-22T00:00:00Z'],
    [MATCH_OVERLAP_ID, MATCH_OVERLAP_NAME, '2026-10-22T00:00:00Z'],
    [MATCH_TRIAGED_ID, MATCH_TRIAGED_NAME, '2026-10-22T00:00:00Z'],
  ]
  return new Map(
    entries.map(([id, testName, opened]) => [
      id,
      {
        id,
        test_name: testName,
        opened,
        release: SAMPLE_RELEASE,
        variants: ['Platform:aws'],
        last_failure: { Time: null, Valid: false },
        views: [{ view_name: VIEW, active: true }],
      },
    ])
  )
}

export function resolvedTriage(overrides = {}) {
  return triageRecord({
    id: RESOLVED_TRIAGE_ID,
    url: RESOLVED_TRIAGE_URL,
    description: 'route flake fixed upstream',
    type: 'test',
    resolved: { Time: TRIAGE_RESOLVED_AT, Valid: true },
    regressions: [
      {
        id: SECOND_REGRESSION_ID,
        test_name: KEPT_TEST_NAME,
        opened: '2026-10-22T00:00:00Z',
        variants: ['Platform:aws'],
      },
    ],
    ...overrides,
  })
}

// A resolved triage whose regression still fails in the current view.
export function failedFixTriage() {
  const record = triageRecord({
    id: FAILED_FIX_TRIAGE_ID,
    url: FAILED_FIX_TRIAGE_URL,
    description: 'pod network fix did not hold',
    resolved: { Time: TRIAGE_RESOLVED_AT, Valid: true },
  })
  record.regressed_tests = {
    [VIEW]: [regressedTest(REGRESSION_ID, { status: -1000 })],
  }
  return record
}

// Two members, one of which has a labelled failed run, so the label filter
// has something to keep and something to hide.
export function labelledTriage() {
  const record = triageRecord({
    regressions: [
      {
        id: REGRESSION_ID,
        test_name: TEST_NAME,
        opened: regressionOpened,
        variants: ['Platform:aws'],
        job_runs: [{ url: LABELLED_RUN_URL, job_labels: [LABEL_ID] }],
      },
      {
        id: SECOND_REGRESSION_ID,
        test_name: KEPT_TEST_NAME,
        opened: '2026-10-22T00:00:00Z',
        variants: ['Platform:aws'],
        job_runs: [
          {
            url: `https://prow.example/view/gs/test-platform-results/logs/periodic-ci-sample/${PASSED_RUN_ID}`,
            job_labels: [],
          },
        ],
      },
    ],
  })
  record.regressed_tests = {
    [VIEW]: [regressedTest(REGRESSION_ID)],
  }
  return record
}

export function jobLabels() {
  return [
    {
      id: LABEL_ID,
      label_title: LABEL_TITLE,
      explanation: 'The etcd leader changed during the run.',
      bugs: [LABEL_BUG],
    },
  ]
}

export function auditLogs() {
  return [
    {
      created_at: '2026-10-24T00:00:00Z',
      user: AUDIT_USER,
      operation: 'update',
      changes: [
        {
          field_name: 'description',
          original: 'pod network flake',
          modified: 'pod network regression',
        },
      ],
    },
    {
      created_at: '2026-10-22T00:00:00Z',
      user: AUDIT_USER,
      operation: 'create',
      changes: [],
    },
  ]
}

// A triage whose regressions are active in two views, so the potential match
// dialog has a view to switch to.
export function matchableTriage() {
  const record = triageRecord()
  record.regressions = record.regressions.map((regression) => ({
    ...regression,
    views: [
      { view_name: OTHER_VIEW, active: true },
      { view_name: VIEW, active: true },
    ],
  }))
  return record
}

export function rolledOffTriage() {
  const record = triageRecord()
  record.regressions = record.regressions.map((regression) => ({
    ...regression,
    views: [{ view_name: VIEW, active: false }],
  }))
  return record
}

function matchedRegression(id, testName, triages = []) {
  return regressedTest(id, {
    test_name: testName,
    test_id: `match-${id}`,
    regression: {
      release: SAMPLE_RELEASE,
      variants: ['Platform:aws', 'Architecture:amd64'],
      triages,
    },
  })
}

// One match per filter so each checkbox changes what is listed.
export function triagePotentialMatches() {
  return [
    {
      regressed_test: matchedRegression(MATCH_SIMILAR_ID, MATCH_SIMILAR_NAME),
      similarly_named_tests: [
        { regression: { id: REGRESSION_ID, test_name: TEST_NAME } },
      ],
      overlapping_job_runs: [],
      confidence_level: 7,
    },
    {
      regressed_test: matchedRegression(MATCH_OVERLAP_ID, MATCH_OVERLAP_NAME),
      similarly_named_tests: [],
      overlapping_job_runs: [
        {
          regression: { id: REGRESSION_ID, test_name: TEST_NAME },
          shared_job_run_ids: [FAILED_RUN_ID],
          overlap_percent: 50,
        },
      ],
      confidence_level: 5,
    },
    {
      regressed_test: matchedRegression(MATCH_TRIAGED_ID, MATCH_TRIAGED_NAME, [
        { id: RESOLVED_TRIAGE_ID },
      ]),
      similarly_named_tests: [],
      overlapping_job_runs: [
        {
          regression: { id: REGRESSION_ID, test_name: TEST_NAME },
          shared_job_run_ids: [FAILED_RUN_ID],
          overlap_percent: 25,
        },
      ],
      confidence_level: 3,
    },
  ]
}

// The regression-to-triage dialog lists triages that look like this regression.
export function regressionPotentialMatches() {
  return [
    {
      triage: triageRecord({
        regressions: [
          {
            id: SECOND_REGRESSION_ID,
            test_name: KEPT_TEST_NAME,
            opened: '2026-10-22T00:00:00Z',
            variants: ['Platform:aws'],
          },
        ],
      }),
      similarly_named_tests: [
        { regression: { id: SECOND_REGRESSION_ID, test_name: KEPT_TEST_NAME } },
      ],
      overlapping_job_runs: [],
      confidence_level: 6,
    },
  ]
}

function testDetailsPath(view) {
  const params = new URLSearchParams({
    view,
    testId: TEST_ID,
    component: COMPONENT,
    capability: CAPABILITY,
    baseRelease: BASE_RELEASE,
    sampleRelease: SAMPLE_RELEASE,
  })
  params.append('includeVariant', 'Platform:aws')
  return `/api/component_readiness/test_details?${params}`
}

export function regressionRecord(links) {
  return {
    id: REGRESSION_ID,
    test_name: TEST_NAME,
    test_id: TEST_ID,
    release: SAMPLE_RELEASE,
    opened: regressionOpened,
    links:
      links === undefined
        ? {
            [`test_details:${OTHER_VIEW}`]: testDetailsPath(OTHER_VIEW),
            [`test_details:${VIEW}`]: testDetailsPath(VIEW),
          }
        : links,
  }
}

export function artifactResults(jobRunIds, withMatches) {
  return {
    job_runs: jobRunIds.map((id) => ({
      id,
      url: `https://prow.example/view/${id}`,
      job_name: 'periodic-ci-sample',
      artifacts: [
        {
          job_run_id: id,
          artifact_path: ARTIFACT_PATH,
          artifact_url: `https://artifacts.example/${id}/${ARTIFACT_PATH}`,
          matched_content: withMatches
            ? {
                line_matches: {
                  matches: [
                    {
                      before: ['starting etcd watch'],
                      match: ARTIFACT_MATCH_LINE,
                    },
                  ],
                },
              }
            : {},
        },
      ],
    })),
  }
}

export function emptyArtifactResults(jobRunIds) {
  return {
    job_runs: jobRunIds.map((id) => ({
      id,
      url: `https://prow.example/view/${id}`,
      job_name: 'periodic-ci-sample',
      // The Go API leaves a run with no matching files as a nil slice.
      artifacts: null,
    })),
  }
}

// A closed regression that rolled off the current report, as in TRT-3006.
export const CLOSED_REGRESSION_ID = 104
export const CLOSED_IN_VIEW_REGRESSION_ID = 105
export const NO_FAILURE_REGRESSION_ID = 106
export const CLOSED_TEST_NAME = 'should keep the pod network after upgrade'
export const CLOSED_IN_VIEW_TEST_NAME = 'should keep egress routes'
export const NO_FAILURE_TEST_NAME = 'should keep DNS answers'
export const HISTORICAL_SAMPLE_START = '2026-09-22T00:00:00Z'
export const HISTORICAL_SAMPLE_END = '2026-09-30T00:00:00Z'
export const HISTORICAL_BASE_START = '2026-05-10T00:00:00Z'
export const HISTORICAL_BASE_END = '2026-06-09T23:59:59Z'
export const HISTORICAL_LAST_FAILURE = '2026-09-29T01:33:26Z'
export const HISTORICAL_CLOSED_AT = '2026-10-02T08:00:00Z'
export const HISTORICAL_RANGE = 'September 22–29, 2026'
const HISTORICAL_PASSED_RUN = '2026-09-24T00:00:00Z'
const historicalVariants = ['Architecture:amd64', 'Platform:aws']

// The historical test_details link the API builds for a closed regression.
// withView: false drops the view, as Generate Report does, so per-view
// closure cannot be checked.
export function historicalTestDetailsPath(
  regressionId = CLOSED_REGRESSION_ID,
  { withView = true } = {}
) {
  const params = new URLSearchParams()
  if (withView) params.set('view', VIEW)
  params.set('testId', TEST_ID)
  params.set('component', COMPONENT)
  params.set('capability', CAPABILITY)
  params.set('baseRelease', BASE_RELEASE)
  params.set('sampleRelease', SAMPLE_RELEASE)
  params.set('baseStartTime', HISTORICAL_BASE_START)
  params.set('baseEndTime', HISTORICAL_BASE_END)
  params.set('sampleStartTime', HISTORICAL_SAMPLE_START)
  params.set('sampleEndTime', HISTORICAL_SAMPLE_END)
  params.append('includeVariant', 'Platform:aws')
  params.append('includeVariant', 'Architecture:amd64')
  params.set('columnGroupBy', 'Architecture,Platform')
  params.set('Architecture', 'amd64')
  params.set('Platform', 'aws')
  params.set('environment', 'Architecture:amd64 Platform:aws')
  params.set('regressionId', String(regressionId))
  return `/api/component_readiness/test_details?${params}`
}

// The Jira bug the regression endpoint preloads with each triage.
export const historicalTriageBug = {
  status: 'Verified',
  components: ['Networking / ovn-kubernetes'],
  release_blocker: 'Approved',
}

export function closedRegression(overrides = {}) {
  const id = overrides.id || CLOSED_REGRESSION_ID
  return {
    id,
    test_id: TEST_ID,
    test_name: CLOSED_TEST_NAME,
    release: SAMPLE_RELEASE,
    base_release: BASE_RELEASE,
    component: COMPONENT,
    capability: CAPABILITY,
    variants: historicalVariants,
    opened: '2026-09-20T00:00:00Z',
    closed: { Time: HISTORICAL_CLOSED_AT, Valid: true },
    last_failure: { Time: HISTORICAL_LAST_FAILURE, Valid: true },
    views: [
      {
        view_name: VIEW,
        active: false,
        closed_at: { Time: HISTORICAL_CLOSED_AT, Valid: true },
      },
    ],
    triages: [
      {
        id: SEEDED_TRIAGE_ID,
        url: JIRA_URL,
        description: 'pod network regression',
        type: 'product',
        created_at: GENERATED_AT,
        updated_at: GENERATED_AT,
        resolved: { Time: HISTORICAL_CLOSED_AT, Valid: true },
        bug: historicalTriageBug,
      },
    ],
    links: {
      self: `/api/component_readiness/regressions/${id}`,
      [`test_details:${VIEW}`]: historicalTestDetailsPath(id),
    },
    ...overrides,
  }
}

// A regression that closed in VIEW but stays open in OTHER_VIEW.
export function closedInViewRegression() {
  return closedRegression({
    id: CLOSED_IN_VIEW_REGRESSION_ID,
    test_name: CLOSED_IN_VIEW_TEST_NAME,
    closed: { Time: null, Valid: false },
    views: [
      {
        view_name: VIEW,
        active: false,
        closed_at: { Time: HISTORICAL_CLOSED_AT, Valid: true },
      },
      { view_name: OTHER_VIEW, active: true },
    ],
    links: {
      [`test_details:${VIEW}`]: historicalTestDetailsPath(
        CLOSED_IN_VIEW_REGRESSION_ID
      ),
    },
  })
}

// A regression closed only in VIEW whose association has no recorded closure
// time.
export function closedInViewWithoutClosedAtRegression() {
  const regression = closedInViewRegression()
  regression.views = regression.views.map((v) =>
    v.view_name === VIEW ? { ...v, closed_at: { Time: null, Valid: false } } : v
  )
  return regression
}

// A resolved triage whose only regression closed and rolled off, so the
// expanded triage has no current regressed_tests.
export function closedRegressionTriage() {
  const record = triageRecord({
    resolved: { Time: HISTORICAL_CLOSED_AT, Valid: true },
  })
  const { triages: _triages, ...regression } = closedRegression()
  record.regressions = [regression]
  record.regressed_tests = {}
  return record
}

// A resolved triage that still has an open regression next to closed ones.
export function mixedRegressionTriage() {
  const record = triageRecord({
    resolved: { Time: HISTORICAL_CLOSED_AT, Valid: true },
  })
  const strip = ({ triages: _triages, ...rest }) => rest
  record.regressions = [
    {
      id: REGRESSION_ID,
      test_name: TEST_NAME,
      test_id: TEST_ID,
      release: SAMPLE_RELEASE,
      opened: regressionOpened,
      variants: historicalVariants,
      closed: { Time: null, Valid: false },
      last_failure: { Time: lastFailure, Valid: true },
      views: [{ view_name: VIEW, active: true }],
      links: { [`test_details:${VIEW}`]: testDetailsPath(VIEW) },
    },
    strip(closedRegression()),
    strip(closedInViewRegression()),
    strip(
      closedRegression({
        id: NO_FAILURE_REGRESSION_ID,
        test_name: NO_FAILURE_TEST_NAME,
        last_failure: { Time: null, Valid: false },
        links: {},
        historical_link_unavailable: {
          [VIEW]: 'no last failure was recorded',
        },
      })
    ),
  ]
  record.regressed_tests = { [VIEW]: [regressedTest(REGRESSION_ID)] }
  return record
}
