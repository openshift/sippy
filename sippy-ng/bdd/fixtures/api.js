import {
  ALT_COMPONENT,
  ALT_SAMPLE_RELEASE,
  artifactResults,
  auditLogs,
  cancelledReport,
  capabilitiesReport,
  componentReport,
  CREATED_LABEL_ID,
  emptyArtifactResults,
  GENERATED_AT,
  jobCoverageDetailsReport,
  jobLabels,
  mainReport,
  membershipReport,
  pagedReport,
  pairReport,
  PINNED_DATE,
  REEVALUATE_BATCH_ID,
  REGRESSION_ID,
  regressionCatalog,
  regressionPotentialMatches,
  regressionRecord,
  releaseCatalog,
  SEEDED_TRIAGE_ID,
  testDetailsReport,
  testsReport,
  triagePotentialMatches,
  views,
} from './data.js'

import { workflowResponse } from './workflowApi.js'

const cors = {
  'access-control-allow-origin': '*',
  'access-control-allow-methods': 'GET,POST,PUT,DELETE,OPTIONS',
  'access-control-allow-headers': '*',
}

export function createApi() {
  return {
    readOnly: false,
    workflow: false,
    workflowModes: {},
    intervalResponseHold: null,
    reportMode: 'ok',
    testDetailsMode: 'ok',
    failNextMutation: false,
    triageListMode: 'ok',
    auditMode: 'ok',
    triageMatchesMode: 'none',
    regressionMatchesMode: 'none',
    regressionMode: 'ok',
    // When set, the regression endpoint answers with this record.
    regressionBody: null,
    artifactMode: 'matches',
    labels: jobLabels(),
    symptoms: [],
    requests: [],
    // Calls the mock has no answer for. The fixture fails the scenario if any arrive.
    unexpectedRequests: [],
    triages: [],
    nextTriageId: SEEDED_TRIAGE_ID + 1,
    _hold: null,
    _releaseHold: null,

    holdCurrentReport() {
      this._hold = new Promise((resolve) => {
        this._releaseHold = resolve
      })
    },

    releaseHeldReport() {
      if (this._releaseHold) {
        this._releaseHold()
        this._releaseHold = null
        this._hold = null
      }
    },

    reportRequests() {
      return this.requests.filter(
        (request) =>
          request.method === 'GET' && isComponentReport(request.pathname)
      )
    },

    mutationRequests() {
      return this.requests.filter((request) =>
        ['POST', 'PUT', 'DELETE'].includes(request.method)
      )
    },

    postRequests() {
      return this.mutationRequests().filter(
        (request) => request.method === 'POST'
      )
    },

    putRequests() {
      return this.requests.filter((request) => request.method === 'PUT')
    },

    forceCloseRequests() {
      return this.postRequests().filter((request) =>
        request.url.includes(
          `/triages/${SEEDED_TRIAGE_ID}/force_close_regressions`
        )
      )
    },

    requestsTo(pattern) {
      return this.requests.filter((request) => pattern.test(request.pathname))
    },

    requestsForPath(path) {
      return this.requests.filter((request) => request.pathname === path)
    },

    deleteRequests() {
      return this.mutationRequests().filter(
        (request) => request.method === 'DELETE'
      )
    },
  }
}

function isLocal(url) {
  return ['127.0.0.1', 'localhost'].includes(url.hostname)
}

export async function installApi(page, api) {
  // Nothing leaves the machine: Jira, Prow, GCS, and any other host are refused.
  await page.context().route(
    (url) => ['http:', 'https:'].includes(url.protocol) && !isLocal(url),
    async (route) => {
      api.unexpectedRequests.push(
        `external ${route.request().method()} ${route.request().url()}`
      )
      await route.abort('blockedbyclient')
    }
  )
  // Context-wide so a triage opened in a new tab is answered by the same mock.
  await page.context().route(
    (url) => isLocal(url) && url.pathname.startsWith('/api/'),
    async (route) => {
      const request = route.request()
      if (request.method() === 'OPTIONS') {
        await route.fulfill({ status: 204, headers: cors })
        return
      }
      const url = new URL(request.url())
      const bodyText = request.postData() || ''
      try {
        api.requests.push({
          method: request.method(),
          url: request.url(),
          pathname: url.pathname,
          search: url.search,
          body: bodyText ? JSON.parse(bodyText) : null,
        })
        const response = await responseFor(api, request.method(), url, bodyText)
        if (response.unexpected) {
          api.unexpectedRequests.push(
            `${request.method()} ${url.pathname}${url.search}`
          )
        }
        if (response.hold) {
          await response.hold
        }
        // A pending response can be cancelled by navigation; that is not a mock error.
        await route
          .fulfill({
            status: response.status,
            contentType: 'application/json',
            headers: cors,
            body: JSON.stringify(response.body),
          })
          .catch(() => {})
      } catch (error) {
        api.unexpectedRequests.push(`mock error ${request.url()}: ${error}`)
        await route
          .fulfill({
            status: 500,
            contentType: 'text/plain',
            headers: cors,
            body: String(error),
          })
          .catch(() => {})
      }
    }
  )
}

async function responseFor(api, method, url, bodyText) {
  const path = url.pathname

  if (api.workflow) {
    const response = workflowResponse(api, method, url, bodyText)
    if (response) return response
  }

  if (path.endsWith('/api/releases')) {
    return ok(releaseCatalog())
  }
  if (path.endsWith('/api/capabilities')) {
    const caps = ['component_readiness', 'openshift_releases', 'local_db']
    if (!api.readOnly) {
      caps.push('write_endpoints')
    }
    return ok(caps)
  }
  if (path.endsWith('/api/report_date')) {
    return ok({ pinnedDateTime: PINNED_DATE })
  }
  if (path.endsWith('/api/component_readiness/views')) {
    return ok(views())
  }
  if (path.endsWith('/api/job_variants')) {
    return ok({
      variants: {
        Platform: ['aws', 'gcp'],
        Architecture: ['amd64'],
        Network: ['ovn'],
      },
    })
  }
  if (path.endsWith('/api/tests/capabilities')) {
    return ok(['sdn', 'storage'])
  }
  if (path.endsWith('/api/tests/lifecycles')) {
    return ok(['blocking', 'informing'])
  }
  if (path.endsWith('/api/tests/bugs')) {
    return ok([])
  }
  const jobsResponse = jobsApiResponse(api, method, url, bodyText)
  if (jobsResponse) {
    return jobsResponse
  }
  if (/\/triages\/\d+\/matches$/.test(path) && method === 'GET') {
    if (api.triageMatchesMode === 'error') {
      return fail(500, `matches failed for ${path}`)
    }
    return ok(api.triageMatchesMode === 'ok' ? triagePotentialMatches() : [])
  }
  if (/\/triages\/\d+\/audit$/.test(path) && method === 'GET') {
    if (api.auditMode === 'error') {
      return fail(500, `audit failed for ${path}`)
    }
    return ok(api.auditMode === 'empty' ? [] : auditLogs())
  }
  if (/\/regressions\/\d+\/matches$/.test(path) && method === 'GET') {
    if (api.regressionMatchesMode === 'error') {
      return ok({ code: 500, message: `matching failed for ${path}` })
    }
    return ok(
      api.regressionMatchesMode === 'ok' ? regressionPotentialMatches() : []
    )
  }
  if (/\/regressions\/\d+$/.test(path) && method === 'GET') {
    return regressionResponse(api, path)
  }
  if (path.endsWith('/force_close_preview')) {
    if (api.reportMode === 'empty-preview') {
      return ok({ would_close: [], would_not_close: [] })
    }
    return ok({
      would_close: [
        {
          regression_id: 101,
          test_name: 'should maintain pod network',
        },
      ],
      would_not_close: [],
    })
  }
  if (path.endsWith('/force_close_regressions') && method === 'POST') {
    const rejected = rejectedMutation(api)
    if (rejected) {
      return rejected
    }
    const payload = JSON.parse(bodyText || '{}')
    const triage = api.triages.find(
      (entry) => String(entry.id) === String(SEEDED_TRIAGE_ID)
    )
    if (triage) {
      triage.regressions = triage.regressions.map((regression) => {
        if (regression.id !== REGRESSION_ID) {
          return regression
        }
        return {
          ...regression,
          force_closed: true,
          force_closed_reason: payload.reason,
          force_closed_by: 'developer',
          force_closed_by_triage_id: SEEDED_TRIAGE_ID,
        }
      })
    }
    return ok({ closed_regression_ids: [REGRESSION_ID] })
  }
  if (path.includes('/api/component_readiness/triages')) {
    return triageResponse(api, method, url, bodyText)
  }
  if (path.endsWith('/api/component_readiness/test_details')) {
    if (api.testDetailsMode === 'empty') {
      return ok({})
    }
    if (api.testDetailsMode === 'error') {
      return fail(500, `test details failed for ${url.search}`)
    }
    if (api.testDetailsMode === 'job-coverage') {
      return ok(jobCoverageDetailsReport())
    }
    return ok(
      testDetailsReport({
        historical: true,
        stale: true,
        lifecycle: 'informing',
        basisFailure: api.testDetailsMode === 'basis-failure',
        untracked: api.testDetailsMode === 'untracked',
      })
    )
  }
  if (isComponentReport(path) && method === 'GET') {
    return componentReportResponse(api, url)
  }
  return unexpected()
}

function regressionResponse(api, path) {
  if (api.regressionBody && api.regressionMode === 'ok') {
    return ok(api.regressionBody)
  }
  switch (api.regressionMode) {
    case 'missing':
      return fail(404, `regression not found: ${path}`)
    case 'error':
      return fail(500, `regression lookup failed: ${path}`)
    case 'no-links':
      return ok(regressionRecord({}))
    case 'bad-path':
      return ok(
        regressionRecord({
          'test_details:5.0-main': '/api/jobs/runs?release=5.0',
        })
      )
    default:
      return ok(regressionRecord())
  }
}

// Labels, symptoms, artifact searches, and symptom re-evaluation.
function jobsApiResponse(api, method, url, bodyText) {
  const path = url.pathname
  if (path.endsWith('/api/jobs/labels')) {
    if (method === 'GET') {
      return ok(api.labels)
    }
    if (method === 'POST') {
      const rejected = rejectedMutation(api)
      if (rejected) {
        return rejected
      }
      const created = { ...JSON.parse(bodyText), id: CREATED_LABEL_ID }
      api.labels.push(created)
      return ok(created)
    }
  }
  if (path.endsWith('/api/jobs/symptoms')) {
    if (method === 'GET') {
      return ok(api.symptoms)
    }
    if (method === 'POST') {
      const rejected = rejectedMutation(api)
      if (rejected) {
        return rejected
      }
      const created = {
        ...JSON.parse(bodyText),
        id: 'created-symptom',
        links: { self: '/api/jobs/symptoms/created-symptom' },
      }
      api.symptoms.push(created)
      return ok(created)
    }
  }
  if (path.endsWith('/api/jobs/artifacts') && method === 'GET') {
    const runs = (url.searchParams.get('prowJobRuns') || '').split(',')
    if (api.artifactMode === 'error') {
      return fail(500, `artifact search failed for ${url.search}`)
    }
    if (api.artifactMode === 'empty') {
      return ok(emptyArtifactResults(runs))
    }
    const withMatches =
      url.searchParams.has('textContains') || url.searchParams.has('textRegex')
    return ok(artifactResults(runs, withMatches))
  }
  if (path.endsWith('/api/jobs/runs/reevaluate') && method === 'POST') {
    const rejected = rejectedMutation(api)
    if (rejected) {
      return rejected
    }
    const ids = JSON.parse(bodyText).prow_job_build_ids || []
    api.reevaluateRequested = ids.length
    return ok({ batch_id: REEVALUATE_BATCH_ID, requested: ids.length })
  }
  if (path.endsWith(`/api/jobs/runs/reevaluate/${REEVALUATE_BATCH_ID}`)) {
    const requested = api.reevaluateRequested || 0
    return ok({
      batch_id: REEVALUATE_BATCH_ID,
      status: 'complete',
      requested,
      completed: requested,
      failed: 0,
      running: 0,
      pending: 0,
    })
  }
  return null
}

// The triage API stores member ids and answers with expanded regressions.
function expandRegressions(regressions) {
  const catalog = regressionCatalog()
  return (regressions || []).map((regression) => ({
    ...(catalog.get(regression.id) || {}),
    ...regression,
  }))
}

function componentReportResponse(api, url) {
  let body
  if (api.reportMode === 'empty') {
    body = { generated_at: GENERATED_AT, rows: [] }
  } else if (api.reportMode === 'cancelled') {
    body = cancelledReport()
  } else if (api.reportMode === 'error') {
    return fail(500, `report failed for ${url.search}`)
  } else {
    body = reportForQuery(api, url)
  }
  // The view query stays pending, including a repeat of that same query, until
  // the test releases it. The replacement sample is the newer selection.
  if (
    api._hold &&
    url.searchParams.get('sampleRelease') !== ALT_SAMPLE_RELEASE
  ) {
    return { status: 200, body, hold: api._hold }
  }
  return ok(body)
}

function reportForQuery(api, url) {
  const component = url.searchParams.get('component')
  const capability = url.searchParams.get('capability')
  const testId = url.searchParams.get('testId')
  const sample = url.searchParams.get('sampleRelease')
  if (testId || capability) {
    return testsReport()
  }
  if (component) {
    return capabilitiesReport()
  }
  if (sample === ALT_SAMPLE_RELEASE) {
    return componentReport(ALT_COMPONENT, -400, [])
  }
  if (api.reportMode === 'pair') {
    return pairReport()
  }
  if (api.reportMode === 'membership') {
    return membershipReport()
  }
  if (api.reportMode === 'paged') {
    return pagedReport()
  }
  return mainReport()
}

function triageResponse(api, method, url, bodyText) {
  const idMatch = url.pathname.match(/\/triages\/(\d+)/)
  if (method === 'POST') {
    const rejected = rejectedMutation(api)
    if (rejected) {
      return rejected
    }
    const payload = JSON.parse(bodyText || '{}')
    const created = {
      id: api.nextTriageId++,
      url: payload.url,
      type: payload.type,
      description: payload.description,
      regressions: expandRegressions(payload.regressions),
      resolved: { Time: null, Valid: false },
      links: {
        self: `/api/component_readiness/triages/${api.nextTriageId - 1}`,
        audit_logs: `/api/component_readiness/triages/${api.nextTriageId - 1}/audit`,
        potential_matches: `/api/component_readiness/triages/${api.nextTriageId - 1}/matches`,
      },
    }
    api.triages.push(created)
    return ok(created)
  }
  if (idMatch && method === 'GET') {
    const found = api.triages.find((triage) => String(triage.id) === idMatch[1])
    if (!found) {
      return fail(404, `triage ${idMatch[1]} not found`)
    }
    return ok(found)
  }
  if (idMatch && method === 'PUT') {
    const rejected = rejectedMutation(api)
    if (rejected) {
      return rejected
    }
    const payload = JSON.parse(bodyText || '{}')
    const index = api.triages.findIndex(
      (triage) => String(triage.id) === idMatch[1]
    )
    if (index === -1) {
      return fail(404, `triage ${idMatch[1]} not found`)
    }
    api.triages[index] = {
      ...api.triages[index],
      ...payload,
      regressions: payload.regressions
        ? expandRegressions(payload.regressions)
        : api.triages[index].regressions,
      id: api.triages[index].id,
      links: api.triages[index].links,
    }
    return ok(api.triages[index])
  }
  if (idMatch && method === 'DELETE') {
    const rejected = rejectedMutation(api)
    if (rejected) {
      return rejected
    }
    api.triages = api.triages.filter(
      (triage) => String(triage.id) !== idMatch[1]
    )
    return ok({})
  }
  if (method === 'GET') {
    if (api.triageListMode === 'error') {
      return fail(500, `triage list failed for ${url.pathname}`)
    }
    return ok(api.triages)
  }
  return unexpected()
}

function isComponentReport(pathname) {
  return pathname.endsWith('/api/component_readiness')
}

function rejectedMutation(api) {
  if (!api.failNextMutation) {
    return null
  }
  api.failNextMutation = false
  return fail(400, 'rejected')
}

function unexpected() {
  return {
    status: 501,
    body: { code: 501, message: 'not mocked' },
    unexpected: true,
  }
}

function ok(body) {
  return { status: 200, body }
}

function fail(status, message) {
  return { status, body: { code: status, message } }
}
