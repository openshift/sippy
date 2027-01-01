# Sippy API

Sippy has a simple REST API at `/api`. The API is used by the front-end.
The docs here may not be fully up-to-date, although we do try not to
break backwards compatability where possible.

For exact API usage, you can use your browser's web developer tools to
examine the requests we make.

## Filtering and sorting

### Filtering

The API's that support filtering, as indicated in their docs below, use a filtering format as follows. The format is
similar to the filtering options used by Material UI's data tables internally.

An individual filter is JSON, in the following format:

```json
{
  "field": "name",
  "operator": "contains",
  "value": "aws"
}
```

The legacy field names `columnField`/`operatorValue` (from MUI X v5) are
also accepted for backward compatibility with existing bookmarks and links.

The `field` must be a simple column name (letters, digits, and underscores, not starting with a digit).
Any other field name is rejected before a query is built, and the request returns HTTP 400.
An operator that is not supported for the field also returns HTTP 400.

- String operators are: contains, starts with, ends with, equals, is empty, is not empty.
- Numerical operators are: =, !=, <, <=, >, >=
- Array operators are: contains

An optional 'not' field may be specified which inverts the operator. For example, the below filter means name does not
contain aws:

```json
{
  "field": "name",
  "not": true,
  "operator": "contains",
  "value": "aws"
}
```

A composed filter consists of one or more filters, along with a logic operator. A logic operator is either `and` or `or`.

Example:

```json
{
  "logicOperator": "and",
  "items": [
    {
      "field": "name",
      "operator": "contains",
      "value": "aws"
    },
    {
      "field": "name",
      "not": true,
      "operator": "contains",
      "value": "upgrade"
    }
  ]
}
```

The legacy top-level field `linkOperator` is also accepted.

The filter should be URI encoded json in the `filter` parameter.

### Sorting

You may sort results by any sortable field in the item by specifying `sortField`, as well `sort` with the value
`asc` or `desc`.

## Release Health

Endpoint: `/api/health`

Returns a summary of overall release health, including the percentage of successful runs of each, as well as a summary
of variant success rates.

<details>
<summary>Example response</summary>

```json
{
  "indicators": {
    "infrastructure": {
      "current": {
        "percentage": 88.88888888888889,
        "runs": 1998
      },
      "previous": {
        "percentage": 95.31914893617022,
        "runs": 1880
      }
    },
    "install": {
      "current": {
        "percentage": 96.53083700440529,
        "runs": 3632
      },
      "previous": {
        "percentage": 98.8409703504043,
        "runs": 3710
      }
    },
    "upgrade": {
      "current": {
        "percentage": 98.50299401197606,
        "runs": 334
      },
      "previous": {
        "percentage": 99.52941176470588,
        "runs": 425
      }
    }
  },
  "variants": {
    "current": {
      "success": 2,
      "unstable": 1,
      "failed": 17
    },
    "previous": {
      "success": 3,
      "unstable": 6,
      "failed": 11
    }
  },
  "last_updated": "2021-08-09T14:12:09.319089659Z"
}
```

</details>

### Parameters

| Option   | Type           | Description                                                                                                              | Acceptable values                        |
|----------|----------------|--------------------------------------------------------------------------------------------------------------------------|------------------------------------------|
| release* | String         | The OpenShift release to return results from (e.g., 4.9)                                                                 | N/A                                      |

`*` indicates a required value.

### Install

| Option   | Type           | Description                                                                                                              | Acceptable values                        |
|----------|----------------|--------------------------------------------------------------------------------------------------------------------------|------------------------------------------|
| release* | String         | The OpenShift release to return results from (e.g., 4.9)                                                                 | N/A                                      |

`*` indicates a required value.

<details>
<summary>Example response</summary>

```json
{
  "column_names": [
    "All",
    "aws"
  ],
  "description": "Install Rates by Operator by Variant",
  "tests": {
    "Overall": {
      "All": {
        "id": 0,
        "name": "All",
        "current_successes": 4045,
        "current_failures": 166,
        "current_flakes": 0,
        "current_pass_percentage": 96.05794348135834,
        "current_runs": 4211,
        "previous_successes": 4260,
        "previous_failures": 54,
        "previous_flakes": 0,
        "previous_pass_percentage": 98.74826147426981,
        "previous_runs": 4314,
        "net_improvement": 0,
        "bugs": null,
        "associated_bugs": null
      },
      "aws": {
        "id": 0,
        "name": "aws",
        "current_successes": 361,
        "current_failures": 6,
        "current_flakes": 0,
        "current_pass_percentage": 98.36512261580381,
        "current_runs": 367,
        "previous_successes": 371,
        "previous_failures": 4,
        "previous_flakes": 0,
        "previous_pass_percentage": 98.93333333333332,
        "previous_runs": 375,
        "net_improvement": 0,
        "bugs": null,
        "associated_bugs": null
      }
    }
  },
  "title": "Install Rates by Operator"
}
```

</details>

### Upgrade

| Option   | Type           | Description                                                                                                              | Acceptable values                        |
|----------|----------------|--------------------------------------------------------------------------------------------------------------------------|------------------------------------------|
| release* | String         | The OpenShift release to return results from (e.g., 4.9)                                                                 | N/A                                      |

`*` indicates a required value.

## Jobs

Endpoint: `/api/jobs`

<details>
<summary>Example response</summary>

```json
[
  {
    "id": 51,
    "name": "periodic-ci-openshift-release-master-ci-4.9-e2e-gcp-upgrade",
    "brief_name": "e2e-gcp-upgrade",
    "variants": [
      "gcp",
      "upgrade"
    ],
    "current_pass_percentage": 10.030395136778116,
    "current_projected_pass_percentage": 10.784313725490197,
    "current_runs": 329,
    "previous_pass_percentage": 35.78274760383386,
    "previous_projected_pass_percentage": 37.45819397993311,
    "previous_runs": 313,
    "net_improvement": -25.752352467055744,
    "test_grid_url": "https://testgrid.k8s.io/redhat-openshift-ocp-release-4.9-informing#periodic-ci-openshift-release-master-ci-4.9-e2e-gcp-upgrade",
    "bugs": [],
    "associated_bugs": [
      {
        "id": 1983758,
        "status": "NEW",
        "last_change_time": "2021-07-27T16:59:31Z",
        "summary": "gcp upgrades are failing on \"Cluster frontend ingress remain available\"",
        "target_release": [
          "---"
        ],
        "component": [
          "Routing"
        ],
        "url": "https://bugzilla.redhat.com/show_bug.cgi?id=1983758"
      }
    ]
  }
]
```

</details>

### Parameters

| Option   | Type           | Description                                                                                                              | Acceptable values                                   |
|----------|----------------|--------------------------------------------------------------------------------------------------------------------------|-----------------------------------------------------|
| release* | String         | The OpenShift release to return results from (e.g., 4.9)                                                                 | N/A                                                 |
| filter   | Filter         | Filters the results by the specified value. Can be specified multiple times, e.g. filterBy=hasBug&filterBy=name&job=aws  | See filtering                                       |
| sortField| Field name     | Sort by this field                                                                                                       |                                                     |
| sort     | asc / desc     | Sort type, ascending or descending                                                                                       | "asc" or "desc"                                     |
| limit    | Integer        | The maximum amount of results to return                                                                                  | N/A                                                 |

`*` indicates a required value.

## Job Details

Endpoint: `/api/jobs/details`

A summary of runs for job(s). Results contains of the following values for each job:

- S success
- F failure (e2e )
- f failure (other tests)
- U upgrade failure
- I setup failure (installer)
- N setup failure (infra)
- n failure before setup (infra)
- R running

<details>
<Summary>Example response</Summary>

```json
{
  "jobs": [
    {
      "name": "periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6",
      "results": [
        {
          "timestamp": "2021-08-06T03:43:59Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1423429598720299008"
        },
        {
          "timestamp": "2021-08-04T03:59:33Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1422754032564310016"
        },
        {
          "timestamp": "2021-08-05T21:24:04Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1423394362347229184"
        },
        {
          "timestamp": "2021-08-09T05:03:12Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1424597097709047808"
        },
        {
          "timestamp": "2021-08-07T14:25:08Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1424003666343366656"
        },
        {
          "timestamp": "2021-08-07T09:15:13Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1423925674229370880"
        },
        {
          "timestamp": "2021-08-06T23:20:49Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1423776089259380736"
        },
        {
          "timestamp": "2021-08-06T19:56:10Z",
          "result": "S",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1423724523844276224"
        },
        {
          "timestamp": "2021-08-07T18:34:51Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1424066513538650112"
        },
        {
          "timestamp": "2021-08-05T19:08:52Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1423360364472438784"
        },
        {
          "timestamp": "2021-08-06T19:16:02Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1423714481237659648"
        },
        {
          "timestamp": "2021-07-27T13:24:55Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1420007279679246336"
        },
        {
          "timestamp": "2021-07-28T12:16:03Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1420352338517823488"
        },
        {
          "timestamp": "2021-07-30T04:20:30Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1420957438630170624"
        },
        {
          "timestamp": "2021-07-29T00:56:17Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1420528516700573696"
        },
        {
          "timestamp": "2021-07-27T15:00:51Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1420031423921786880"
        },
        {
          "timestamp": "2021-07-27T05:53:11Z",
          "result": "F",
          "url": "https://prow.ci.openshift.org/view/gcs/origin-ci-test/logs/periodic-ci-openshift-release-master-nightly-4.9-e2e-metal-ipi-ovn-ipv6/1419893597473345536"
        }
      ]
    }
  ],
  "start": "2021-07-26",
  "end": "2021-08-09"
}
```

</details>

### Parameters

| Option   | Type           | Description                                                                                                              | Acceptable values                        |
|----------|----------------|--------------------------------------------------------------------------------------------------------------------------|------------------------------------------|
| release* | String         | The OpenShift release to return results from (e.g., 4.9)                                                                 | N/A                                      |
| job      | String         | Return only jobs containing only containing this value in their name                                                     | N/A                                      |
| limit    | Integer        | The maximum amount of results to return                                                                                  | N/A                                      |

## Job Run Labels

Endpoints:

- `GET /api/jobs/labels` lists label definitions.
- `POST /api/jobs/labels` creates a label definition.
- `GET /api/jobs/labels/{id}` retrieves one label definition.
- `PUT /api/jobs/labels/{id}` fully replaces one label definition.
- `DELETE /api/jobs/labels/{id}` soft-deletes one label definition.

Label definitions include the immutable `id`, human-readable `label_title`, Markdown
`explanation`, optional `hide_display_contexts`, and `bugs`. The `bugs` field is an array of Jira
issue keys such as `OCPBUGS-12345`. Responses always return an array for `bugs`, including `[]` for
labels without associated issues. Jira keys are validated syntactically, but the API does not look
up issues in Jira.

PUT requests use full-replacement semantics. Clients must send the complete label definition,
including `bugs` and `hide_display_contexts` when those values should be retained.

## Re-evaluate Job Run Symptoms

Endpoint: `POST /api/jobs/runs/reevaluate`

Re-runs all symptom definitions against the artifacts for specified job runs and updates
BigQuery, GCS, and PostgreSQL with the results. Requires `--enable-write-endpoints`.

### Request

```json
{
  "prow_job_build_ids": ["1234567890", "0987654321"],
  "dry_run": false
}
```

Maximum 10,000 unique job run IDs per request. IDs must be numeric strings.

### Response (202 Accepted)

The response contains `batch_id`, `requested`, and a `links.status` URL for polling.

```json
{
    "batch_id": "d15dff1f-431c-48db-aa37-628ab42d755e",
    "links": {
        "status": "http://localhost:8080/api/jobs/runs/reevaluate/d15dff1f-431c-48db-aa37-628ab42d755e"
    },
    "requested": 3
}
```

### Status

Poll the status link with `GET /api/jobs/runs/reevaluate/{batch_id}` for batch
counts and per-item progress. Each item includes `item_key`, item `state`, and
an optional `result` object. Most state values come directly from River's job
state enum (e.g. `available`, `running`, `completed`, `cancelled`, `discarded`).
Two synthetic states cover items outside River's lifecycle: `not_enqueued` (the
batch fan-out has not yet created a River job for this item) and `orphaned` (the
item references a River job that no longer exists, e.g. cleaned up by River's
job retention):

```json
{
  "batch_id": "<id>",
  "status": "running",
  "requested": 4,
  "enqueued": 3,
  "deduped": 1,
  "completed": 2,
  "failed": 1,
  "running": 1,
  "pending": 0,
  "items": [
    {
      "item_key": "1234567890",
      "state": "completed",
      "result": {
        "prow_job_build_id": "1234567890",
        "status": "success",
        "symptoms_evaluated": 42,
        "symptoms_matched": ["SomeSymptom"],
        "labels_applied": ["SomeLabel"],
        "bq_entries_written": 1,
        "gcs_artifacts_written": 1,
        "postgres_updated": true,
        "links": {
          "job_run": "https://prow.ci.openshift.org/view/gs/test-platform-results/logs/example/1234567890",
          "symptom:SomeSymptom": "/api/jobs/symptoms/SomeSymptom"
        }
      }
    },
    ...
  ]
}
```

`result` contains the latest output recorded by the River job, including failed attempts
and dry-run matches. Retries replace output when they record a new result. Execution `state`
remains authoritative for queue progress; a failed attempt's result may be present while a
retry is pending. Deduplicated items read the same job output. Items without output, including
older jobs and jobs removed by River cleanup, omit `result`. Zero-valued optional result
fields are omitted. Results become available when the attempt finishes.

### Result status values

- `success` - re-evaluation completed and all backends updated.
- `missing_error` - the job run ID was not found in the database.
- `eval_error` - artifact scanning failed (timeout, GCS error, database error).
- `rewrite_error` - scanning succeeded but writing to BQ/GCS/PostgreSQL failed.

### Cancel a batch

Endpoint: `DELETE /api/jobs/runs/reevaluate/{batch_id}`

Requires `--enable-write-endpoints`. No request body is needed. Requests cancellation
of the batch's non-completed River jobs and marks the batch as `cancelled`. Jobs that
have already completed are left alone.

On success, returns `200 OK` with the same batch status response shape as the status
endpoint above, including `batch_id`, `status: "cancelled"`, counts, and `items`.
Running jobs may still be finishing when the response is returned; poll the status
endpoint for updated per-item progress.

If the batch is already `complete`, `failed`, or `cancelled`, returns `409 Conflict`
(`ErrBatchTerminal`). For example, cancelling an already-cancelled batch returns:

```json
{
  "code": 409,
  "message": "batch is already in a terminal status: batch d15dff1f-431c-48db-aa37-628ab42d755e has status \"cancelled\""
}
```

Other errors: `400 Bad Request` for an invalid batch UUID, `404 Not Found` if the
batch does not exist, `503 Service Unavailable` if batch cancellation is not
configured, and `500 Internal Server Error` if cancellation fails unexpectedly.

## Tests

Endpoint: `/api/tests`

### Parameters

| Option   | Type           | Description                                                                               | Acceptable values                                   |
|----------|----------------|-------------------------------------------------------------------------------------------|-----------------------------------------------------|
| release* | String         | The OpenShift release to return results from (e.g., 4.9)                                  | N/A                                                 |
| filter   | Filter         | Filters the results by the specified value.                                               | See filtering                                       |
| sortField| Field name     | Sort by this field                                                                        |                                                     |
| sort     | asc / desc     | Sort type, ascending or descending                                                        | "asc" or "desc"                                     |
| limit    | Integer        | The maximum amount of results to return                                                   | N/A                                                 |

`filter` supports a `lifecycle` field (`equals` or `!=` operators only; other operators return a
400) to restrict results to a test lifecycle (`blocking` or `informing`). It narrows which
underlying test runs are aggregated; it is not returned as a field on results, and
blocking/informing runs for the same test are combined into a single row when no lifecycle filter
is applied. This filter is only supported against the Postgres-backed report (`/api/tests`); using
it against `/api/tests/v2` (BigQuery) returns a 400, since the underlying BigQuery comparison
tables don't carry a lifecycle column.

<details>
<summary>Example response</summary>

```json
[
  {
    "id": 253,
    "name": "[sig-network-edge] Cluster frontend ingress remain available",
    "current_successes": 554,
    "current_failures": 31,
    "current_flakes": 201,
    "current_pass_percentage": 94.70085470085469,
    "current_runs": 786,
    "previous_successes": 734,
    "previous_failures": 25,
    "previous_flakes": 242,
    "previous_pass_percentage": 96.70619235836627,
    "previous_runs": 1001,
    "net_improvement": -2.005337657511575,
    "bugs": [
      {
        "id": 1980141,
        "status": "POST",
        "last_change_time": "2021-08-03T14:02:12Z",
        "summary": "NetworkPolicy e2e tests are flaky in 4.9, especially in stress",
        "target_release": [
          "4.9.0"
        ],
        "component": [
          "Networking"
        ],
        "url": "https://bugzilla.redhat.com/show_bug.cgi?id=1980141"
      },
      {
        "id": 1983829,
        "status": "NEW",
        "last_change_time": "0001-01-01T00:00:00Z",
        "summary": "ovn-kubernetes upgrade jobs are failing disruptive tests",
        "target_release": [
          "4.9.0"
        ],
        "component": [
          "Networking"
        ],
        "url": "https://bugzilla.redhat.com/show_bug.cgi?id=1983829"
      },
      {
        "id": 1981872,
        "status": "NEW",
        "last_change_time": "2021-08-03T17:13:35Z",
        "summary": "SDN networking failures during GCP upgrades",
        "target_release": [
          "4.9.0"
        ],
        "component": [
          "Networking"
        ],
        "url": "https://bugzilla.redhat.com/show_bug.cgi?id=1981872"
      }
    ],
    "associated_bugs": [
      {
        "id": 1983758,
        "status": "NEW",
        "last_change_time": "2021-07-27T16:59:31Z",
        "summary": "gcp upgrades are failing on \"Cluster frontend ingress remain available\"",
        "target_release": [
          "---"
        ],
        "component": [
          "Routing"
        ],
        "url": "https://bugzilla.redhat.com/show_bug.cgi?id=1983758"
      },
      {
        "id": 1943334,
        "status": "POST",
        "last_change_time": "2021-07-23T10:58:19Z",
        "summary": "[ovnkube] node pod should taint NoSchedule on termination; clear on startup",
        "target_release": [
          "---"
        ],
        "component": [
          "Networking"
        ],
        "url": "https://bugzilla.redhat.com/show_bug.cgi?id=1943334"
      },
      {
        "id": 1987046,
        "status": "POST",
        "last_change_time": "2021-07-30T07:02:22Z",
        "summary": "periodic ci-4.8-upgrade-from-stable-4.7-e2e-*-ovn-upgrade are permafailing on service/ingress disruption",
        "target_release": [
          "4.8.z"
        ],
        "component": [
          "Networking"
        ],
        "url": "https://bugzilla.redhat.com/show_bug.cgi?id=1987046"
      }
    ]
  }
]
```

</details>

## Feature Gates

### List Feature Gates

Endpoint: `/api/feature_gates`

Returns all feature gates and their test counts for a release. Each gate includes
lightweight HATEOAS links (`ui_detail` and `api_detail`) for navigation.

| Option   | Type   | Description                                              |
|----------|--------|----------------------------------------------------------|
| release* | String | The OpenShift release to return results from (e.g., 5.0) |
| filter   | Filter | Filters the results. See filtering above.                |

### Feature Gate Detail

Endpoint: `/api/feature_gates/{feature_gate}`

Returns a single feature gate with full HATEOAS links for test queries
(`gate_tests`, `install_tests`, `gate_job_tests`, `ui_detail`).
The `install_tests` link is only present for gates whose name contains "Install".

The response includes a `promotion` object with promotion readiness data:
per-variant test pass rates, overall sufficiency, warnings, and errors.
The promotion evaluation is computed from the same data that the `gate_tests`
and `install_tests` HATEOAS links point to. Both the links and the promotion
logic use canonical filter definitions from
`pkg/api/featuregatepromotion/filters.go`, ensuring they always stay in sync.

| Option        | Type   | Description                                              |
|---------------|--------|----------------------------------------------------------|
| release*      | String | The OpenShift release to return results from (e.g., 5.0) |
| feature_gate  | Path   | The feature gate name (in the URL path)                  |

## Disruption Scan

Endpoint: `/api/disruption/scan`

`GET` is a read-only scan of V5 disruption percentiles against the alert-parity rules, for every release with
the `disruptionTracking` capability that is in development on the report date. Served only when
`sippy serve` runs with `--disruption-scan-config` and BigQuery (`501` otherwise); see
[config/README.md](../../config/README.md#disruption-scan). Computed scans are cached; a cached
response has `cached: true` and keeps its original `generated_at`. A current scan is cached until
the next UTC midnight, capped at 15 minutes if any release has missing or incomplete data, or one
hour if data is stale but not missing or incomplete. The one-hour cap lets the raw freshness
reason refresh even if the report dates do not change. New report dates still change the scan
cache key when the report-date lookup refreshes. Concurrent identical requests share one
computation, which continues if the request that started it ends but is limited to five minutes.
A current scan ignores report dates after today.

The response gives an overall `status` (only `no_qualifying_change` asserts that complete, fresh
data showed nothing), per-release coverage and freshness, ranked qualifying `series` with their
evidence, the evaluated `config`, and HATEOAS `links` to the current scan and neighboring report
dates. `no_qualifying_change` means none of the assessable series qualified, not that every series
had a baseline: series without a baseline row (for example, backends added after the previous GA),
or whose delta against it overflows to infinity at every percentile the rules use, are counted per
baseline and upgrade type in `coverage.baseline_gaps`, and a release is only `incomplete` for
baselines when no series joins one. Finite rows can still overflow when subtracted. Each rule
checks only its own percentile, so an overflowing P50 does not hide a qualifying P75 or P95 match;
series a rule cannot assess for that reason are counted per rule in `coverage.overflow_gaps`, and a
series' `deltas` omit a comparison with an overflowing percentile. A rule that holds over earlier
reports treats a held report with a current row but no baseline row as a non-match, as the alert
would (for example, around a GA transition when the older previous GA lacks the series' upgrade
class). Such series are counted per rule in `coverage.held_baseline_gaps` without changing freshness
or status. Held reports missing the current row are not counted, and neither are series the rule
cannot compare on the report date, which `coverage.baseline_gaps` already covers. Scanned releases are listed newest first, followed by skipped ones, also newest first. When several releases share the latest GA date, the
previous GA baseline is the highest version. Field meanings are documented on the `Scan` type in
`pkg/disruptionscan/types.go`.

For stale or incomplete releases, the scanner checks the latest job start time
in the preceding 30 days of raw disruption data. It uses the Jobs table's release
mapping when available.
Otherwise it takes the last hyphen-delimited release version before any
`-upgrade-from-` suffix, so the source release in that suffix is ignored. For
multi-upgrade names without that suffix, the last release version is the target.
If the start time is older than `freshness.max_raw_run_age_hours`, the freshness
reason gives that time in UTC instead of the report-based reasons. If the release
has no runs in that window, the reason reports that no disruption job runs were
loaded in the last 30 days. A recent run or a failed lookup leaves the original
reasons intact. Read-only replays use the end of the requested UTC day (or now,
if earlier) as the window's cutoff.

| Option  | Type   | Description |
|---------|--------|-------------|
| as_of   | String | Report date to replay (`YYYY-MM-DD`), with no side effects. Future dates return `400`. |
| release | String | Scan only this release. A release without the `disruptionTracking` capability returns `400`. |

The scan is read-only. The daily CronJob reconciles episodes from scan reports.

## Disruption Episodes

Episode routes require `disruption_episodes`, enabled by `--disruption-scan-config` and PostgreSQL.
They do not require BigQuery. Writes also require `write_endpoints` and authentication, and audit
changes under the effective user (via `X-Acting-For` for trusted delegates).

| Method and path | Response |
| --- | --- |
| `GET /api/disruption/episodes` | A page of episodes ordered by latest severity, highest first. |
| `GET /api/disruption/episodes/{id}` | An episode with its snapshots and investigations. |
| `POST /api/disruption/episodes/{id}/investigations` | The recorded investigation, with a link to its episode. |
| `PATCH /api/disruption/episodes/{id}` | The updated episode and its links, without history. |

- **List:** Filter by `release`, `state`, `verdict`, `backend`, or `needs_investigation=true`
  (open only). Use `limit` (default 100, max 500) and `offset`, or follow `links.next`.
- **Investigate:** Send `verdict`, `summary`, and a non-null JSON `payload`. Optional fields are `jira_link`
  and `request_id` (for correlation, not idempotency). Recording an investigation moves `open` to `investigated`.
- **Update:** Send any of `state`, `recheck_after`, and `jira_link`. States are `open`, `investigated`,
  `filed`, `fix_pending`, `recovered`, and `dismissed`. Entering `fix_pending` requires a UTC report
  date (`YYYY-MM-DD`). Send an empty `jira_link` to clear it. A GA closure cannot change state,
  and only one episode per series can be active.

Manual writes and report reconciliation do not overlap. A report selects the active episode for its
series, or the newest episode by ID if none is active, after any in-progress manual write commits.
If a qualifying report interrupts a dismissed episode's quiet streak without reopening it, the
episode stays dismissed and its latest evidence and severity reflect the report.

## Component Readiness Test Details

Endpoint: `GET /api/component_readiness/test_details`

Component Readiness date-time parameters accept RFC3339 offsets and are
interpreted in UTC. PostgreSQL aggregate windows use UTC calendar dates.

Returns per-job-run test results where available. PostgreSQL GA base windows
with a snapshot show available raw runs and snapshot counts without individual
run links for keys without raw runs. Jobs and test keys absent from the
snapshot can still show retained raw runs with zero snapshot counts. Before a
snapshot exists for the release and window, PostgreSQL uses its ordinary
raw-run and prefix-sum paths. A preserved GA aggregate can differ from raw
details until refreshed. Runs may include applied `job_labels` when supplied
by the selected data provider.

PostgreSQL ordinary release queries select runs by their recorded run release
and time window, even if the job is now attributed to a different release.
This historical-run-release guarantee does not apply to the synthetic
spot-check selector, which still filters on the current `pj.release` value.
PostgreSQL pull request and payload sample selectors use their matching run
criteria.

### Parameters

| Option         | Type   | Description |
|----------------|--------|-------------|
| testLifecycles | String (repeated) | Lifecycle values (e.g. `testLifecycles=blocking&testLifecycles=informing`) to restrict both the row filter and the `test_failures` count to matching tests. Applied only to sample data; base details remain unfiltered. When set, `test_failures` is computed as a COUNT(DISTINCT test) of failures in the requested lifecycles rather than the pre-computed total on the job run. Omit to include all lifecycles. Job coverage tests (`jobcoverage:` IDs) are the exception: their runs report the pre-computed total, so failures of untracked tests stay visible, and lifecycles only decide whether a failure counts as tracked. |
| sampleStartTime, sampleEndTime, baseStartTime, baseEndTime | String (RFC 3339) | Explicit window boundaries; they override the view's defaults. Sample filters use `>= start AND < end`. Boundaries that have already passed are used exactly. Only a boundary on today's UTC date that is at or after the current time is rounded to the cache rounding factor. |
| regressionId | Number | Present on historical `test_details` links (closed regressions, and views where the regression closed while staying open elsewhere). The API ignores it; the UI uses it to load closure details from `GET /api/component_readiness/regressions/{id}`. |

Links to this endpoint are published as HATEOAS `test_details:<view>` links on
regression records. See [Component Readiness Regressions](#component-readiness-regressions).

Each analysis carries a `comparison` naming how its status was decided:
`fisher_exact` (sample compared with basis), `pass_rate` (sample pass rate
compared with a configured required pass rate), `spot_check` (see
`docs/features/spot-check-jobs.md`), or `job_coverage`. `spot_check` and
`job_coverage` never have a basis, and a `pass_rate` analysis for a new test may
not either, so do not assume `base_stats` is present. Job coverage test IDs start with
`jobcoverage:` and are drilled into like any other test, with the request's
sample window. A `testId` of that form enables the check even when the view
does not (see `docs/features/job-coverage.md`).

## Component Readiness Triages

Endpoint: `GET /api/component_readiness/triages`

Lists triage records. Supports an optional `view` query parameter to filter triages
to those associated with regressions active in the specified component readiness view.
When `view` is omitted, triages from all views are eligible. Archived triages are
excluded by default. A triage is archived when its resolution is strictly more than
90 elapsed days (2160 hours) ago and every associated regression release has a
known `release_definitions.ga_date` on or before the current UTC date. Regression
closure and view activity do not affect archival eligibility. Missing release
metadata or GA dates keep a triage visible. Reopening a triage or adding a non-GA
release association automatically restores it to ordinary listings.

Use `include_archived=true` for historical listings. This bypasses only archival,
so `view` and `fields` still apply. Records and regression associations are retained;
all other triage endpoints, regression triage associations, and the regression
potential-match endpoint continue to access historical triages. Frontend listings
and reuse selectors use ordinary listings, with view filters where applicable,
preserving non-archived cross-release candidates. There is no separate BigQuery
triage listing implementation. The `sippy` MCP server's `list_triages` tool
(`mcp/sippy/`) calls this endpoint, adding `fields` without `regressions` when
`include_archived=true` because each regression embeds its job-run history.

### Parameters

| Option | Type   | Description                                                                 | Acceptable values |
|--------|--------|-----------------------------------------------------------------------------|-------------------|
| view   | String | Filter triages to those linked to regressions active in this view (e.g., 4.18-main). Optional; omit to list across all views. | N/A               |
| include_archived | Boolean | Set to `true` to include archived triages. Defaults to `false`. | `true`, `false` |
| fields | String | Comma-separated top-level JSON field names to include, such as `id,description` or `id,url,description,updated_at`. Omit or leave empty for the full response. Nested field selection is not supported. | Public JSON fields on a triage record. |

Field selection changes the response shape, not which triages are returned, and can be
combined with `view`. Unknown or malformed field names return `400 Bad Request`.
HATEOAS `links` are always included. Normal JSON behavior for null values and omitted
empty fields is preserved. Field selection is applied only to the API response;
database queries and association loading are unchanged.
Clients must retrieve the full record before submitting a replacement with `PUT`.

Endpoint: `GET /api/component_readiness/triages/{id}`

Returns a single triage record by ID. Use `expand=regressions` to include
regressed test summaries. `regressed_tests` only contains views where the
regression is still active in the current report; closed regressions are absent
from it. Regression job runs in the response may contain applied `job_labels`.

In both the list and single triage responses, each embedded regression carries
the same HATEOAS `links` as `GET /api/component_readiness/regressions/{id}`,
including current and historical `test_details:<view>` links (see
[Component Readiness Regressions](#component-readiness-regressions)). If the
release list cannot be loaded, regression links are omitted from the response
and a single warning is logged. The list endpoint skips this work when `fields`
omits `regressions`. Triages returned by `POST` and `PUT` do not include
regression links; fetch the triage with `GET` to get them.

Endpoint: `POST /api/component_readiness/triages`

Creates a new triage record.

Endpoint: `PUT /api/component_readiness/triages/{id}`

Updates an existing triage record.

Endpoint: `DELETE /api/component_readiness/triages/{id}`

Deletes a triage record.

Endpoint: `POST /api/component_readiness/triages/{id}/force_close_regressions`

Force closes the open regressions associated with a resolved triage that existed at its
resolution time (opened strictly before `resolved`). Force closed regressions are excluded from
the regression reuse window (regressionHysteresisDays), so they are not reopened for unrelated
failures. This prevents generic tests (for example "install should succeed") from staying open
for weeks with false "pants on fire" or "failed fix" status.

Each regression is closed at the triage's resolution time and records, directly on the
regression row, that it was force closed, by which user, for what reason, and the triage that
drove the action. The operation is idempotent: regressions that opened at or after the
resolution time, or that are already closed, are left untouched.

The triage must be resolved. If it is not, the endpoint returns `400 Bad Request` with the
message "Cannot force-close regressions for an unresolved triage. Resolve the triage first."
This is a write endpoint and requires the `write_endpoints` capability.

The closing user is taken from the `X-Forwarded-User` header, or from `X-Acting-For` when the
request comes from a trusted delegator (which must send it, or gets `400 Bad Request`; see
[config/README.md](../../config/README.md#trusted-delegators)). A request without a user returns
`401 Unauthorized`, except when `DEV_MODE=1` (local development and agentic-staging), in which case
the request is attributed to the mock user `developer`. See
[DEVELOPMENT.md](../../DEVELOPMENT.md#mock-authentication-local-and-agentic-staging).

### Request body

| Field  | Type   | Description                                              | Required |
|--------|--------|----------------------------------------------------------|----------|
| reason | String | The reason the regressions are being force closed.       | Yes      |

`reason` is required and must be non-empty (a blank or whitespace-only value returns
`400 Bad Request`). A non-numeric or negative triage `id` in the path returns `400 Bad Request`,
and a triage `id` that does not exist returns `404 Not Found`.

### Response

| Field                   | Type            | Description                                                     |
|-------------------------|-----------------|-----------------------------------------------------------------|
| closed_regression_ids   | Array of number | IDs of the regressions that were open and got closed.           |
| timestamp               | String (time)   | The closed time applied to the regressions (the resolution time). |
| links                   | Object          | HATEOAS links (`self`, `triage`, `force_close`, `force_close_preview`). |

The regression record returned by `GET /api/component_readiness/regressions/{id}` includes
`force_closed`, `force_closed_by`, `force_closed_reason`, and `force_closed_by_triage_id`
directly (no join is required, the data is stored on the regression).

Endpoint: `GET /api/component_readiness/triages/{id}/force_close_preview`

Previews (dry run) what `force_close_regressions` would do for a resolved triage, without
modifying anything. Use it to review which regressions would close and to spot any that kept
failing after the claimed resolution before committing. The triage must be resolved; otherwise
the endpoint returns `400 Bad Request` with the same message as the force close endpoint. A
non-numeric or negative triage `id` returns `400 Bad Request`, and a triage `id` that does not
exist returns `404 Not Found`.

### Preview response

| Field           | Type            | Description                                                          |
|-----------------|-----------------|---------------------------------------------------------------------|
| triage_id       | Number          | The triage being previewed.                                         |
| resolved        | String (time)   | The triage's resolution time (the cutoff used for scoping).         |
| would_close     | Array of object | Open regressions that opened strictly before the resolution time (would close). |
| would_not_close | Array of object | Regressions opened at or after the resolution time (left untouched). |
| links           | Object          | HATEOAS links (`self`, `triage`, `force_close`, `force_close_preview`). |

Each regression object in `would_close` / `would_not_close` includes:

| Field                         | Type            | Description                                                     |
|-------------------------------|-----------------|-----------------------------------------------------------------|
| regression_id                 | Number          | The regression ID.                                              |
| test_name                     | String          | The regressed test name.                                        |
| variants                      | Array of string | The regression's variants.                                      |
| opened                        | String (time)   | When the regression opened.                                     |
| closed                        | String (time)   | When the regression closed, if already closed.                  |
| last_failure_before_resolution| String (time)   | Most recent failing job run at or before the resolution time.   |
| first_failure_after_resolution| String (time)   | Earliest failing job run after the resolution time, if any (a gap indicator that the test kept failing). |
| links                         | Object          | HATEOAS links for the regression (`self` points to its detail endpoint). |

## Component Readiness Regressions

Endpoints:

* `GET /api/component_readiness/regressions?release=<release>` (or `view=<view>`, optionally `test=<name>`)
* `GET /api/component_readiness/regressions/{id}`

Regression records include HATEOAS `links`: `self`, plus one
`test_details:<view>` link per recorded view association. The same links are
added to regressions embedded in triage responses.

| Regression | View association | `test_details:<view>` link |
|------------|------------------|----------------------------|
| Open | Active | The view's current report. |
| Open | Inactive (closed in this view only) | Historical report. |
| Closed, including force closed | Any | Historical report. |

Historical links reconstruct the query that showed the regression, using the
view's current configuration:

* `sampleRelease` is the regression's release. `sampleStartTime` is 00:00 UTC
  seven calendar days before the UTC date of `last_failure`, and
  `sampleEndTime` is the following UTC midnight after that date (exclusive), so
  the last failure is always included. For example, a last failure of
  `2026-09-29T01:33:26Z` gives `2026-09-22T00:00:00Z` to `2026-09-30T00:00:00Z`.
* The basis comes from the view. Expressions relative to `now` are evaluated
  relative to the last failure; GA-based and absolute dates keep their meaning.
  `testBasisRelease` is added when the regression was detected against an
  earlier release.
* The test ID, component, capability, and every regression variant are included,
  along with the view's grouping, variant options, test filters, and advanced
  options.
* `regressionId=<id>` identifies the regression for the UI.

Concrete dates are serialized, so reopening a link never moves its windows. No
historical link is returned when the regression has no `last_failure`, when the
view is no longer configured, when the view's basis cannot be resolved, or for
spot-check regressions (test IDs starting with `spotcheck-`). Test details
resolve a view's spot-check samples from the current time rather than from the
URL's sample dates, so a historical spot-check link would show recent runs.

When a closed view association has no historical link, the record's
`historical_link_unavailable` object maps that view name to a human-readable
reason, so clients can explain the gap without re-deriving it:

| Reason | Cause |
|--------|-------|
| `no last failure was recorded` | The regression has no `last_failure`. |
| `spot-check reports always cover recent runs` | Spot-check regression. |
| `this view is no longer configured` | The view was removed from configuration. |
| `the view's basis could not be resolved for the last failure` | Any other failure to build the link. |

The field is omitted when every closed association has a link. Reasons are
display text and may be reworded; do not match on them. A historical link only
describes a query; whether the providers still hold data for the
window is determined when it is opened. See
[docs/features/component-readiness-triage.md](../../docs/features/component-readiness-triage.md#reviewing-closed-regressions).
