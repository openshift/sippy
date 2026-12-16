import { BooleanParam, useQueryParam } from 'use-query-params'
import {
  Button,
  Checkbox,
  CircularProgress,
  Dialog,
  DialogActions,
  DialogContent,
  DialogTitle,
  FormControl,
  FormControlLabel,
  FormGroup,
  InputLabel,
  MenuItem,
  Select,
  Tooltip,
  Typography,
} from '@mui/material'
import { Close } from '@mui/icons-material'
import { CloseButton } from './TriageStyledComponents'
import { CompReadyVarsContext } from './CompReadyVars'
import { DataGrid, GridToolbar } from '@mui/x-data-grid'
import { generateTestDetailsReportLink } from './CompReadyUtils'
import { relativeTime } from '../helpers'
import { styled } from '@mui/material/styles'
import CompSeverityIcon from './CompSeverityIcon'
import PropTypes from 'prop-types'
import React, { Fragment, useContext } from 'react'

const FilterFormGroup = styled(FormGroup)(({ theme }) => ({
  display: 'flex',
  flexDirection: 'row',
  gap: theme.spacing(2),
  alignItems: 'center',
}))

const CenteredFlexCell = styled('div')({
  display: 'flex',
  justifyContent: 'center',
  alignItems: 'center',
  height: '100%',
})

const ConfidenceCell = styled('div')({
  cursor: 'help',
  width: '100%',
  height: '100%',
  display: 'flex',
  alignItems: 'center',
})

const LoadingContent = styled('div')({
  textAlign: 'center',
  padding: '40px',
})

const FilterBar = styled('div')({
  marginBottom: '16px',
  display: 'flex',
  alignItems: 'center',
  justifyContent: 'space-between',
  gap: '16px',
})

const FilterSection = styled('div')({
  display: 'flex',
  alignItems: 'center',
  gap: '16px',
})

// The DataGrid applies a new `columns` prop in an effect, after the render
// that a click triggers. A checkbox reading selection from a renderCell
// closure is therefore stale for that render, and React reverts the click
// until the grid catches up. Context reaches the cell in the same render.
const SelectedRegressionsContext = React.createContext({
  selectedRegressions: [],
  setRegressionSelected: () => {},
})

function MatchSelectCheckbox({ regressionId }) {
  const { selectedRegressions, setRegressionSelected } = useContext(
    SelectedRegressionsContext
  )
  return (
    <input
      type="checkbox"
      checked={selectedRegressions.includes(regressionId)}
      onChange={(e) => setRegressionSelected(regressionId, e.target.checked)}
    />
  )
}

MatchSelectCheckbox.propTypes = {
  regressionId: PropTypes.number.isRequired,
}

export default function TriagePotentialMatches({
  triage,
  setMessage,
  setLinkingComplete,
}) {
  const [isModalOpen, setIsModalOpen] = React.useState(false)
  const [selectedView, setSelectedView] = React.useState('')
  const [availableViews, setAvailableViews] = React.useState([])
  const [potentialMatches, setPotentialMatches] = React.useState([])
  const [isLoading, setIsLoading] = React.useState(false)
  const [selectedRegressions, setSelectedRegressions] = React.useState([])
  const [isLinking, setIsLinking] = React.useState(false)
  const [filterSimilarNames, setFilterSimilarNames] = React.useState(true)
  const [filterOverlappingJobRuns, setFilterOverlappingJobRuns] =
    React.useState(true)
  const [filterAlreadyTriaged, setFilterAlreadyTriaged] = React.useState(false)
  const { view } = useContext(CompReadyVarsContext)

  const [autoOpenMatches, setAutoOpenMatches] = useQueryParam(
    'openMatches',
    BooleanParam
  )

  // Extract unique active view names from triage regressions; default to first, preferring -main views
  React.useEffect(() => {
    if (!triage.regressions || triage.regressions.length === 0) {
      setAvailableViews([])
      setSelectedView('')
      return
    }

    const viewSet = new Set()
    triage.regressions.forEach((regression) => {
      if (regression.views) {
        regression.views.forEach((rv) => {
          if (rv.active) viewSet.add(rv.view_name)
        })
      }
    })

    const views = [...viewSet].sort((a, b) => {
      const aMain = a.endsWith('-main')
      const bMain = b.endsWith('-main')
      if (aMain && !bMain) return -1
      if (!aMain && bMain) return 1
      return a.localeCompare(b)
    })
    setAvailableViews(views)

    if (views.length === 0) {
      setSelectedView('')
    } else if (!selectedView || !views.includes(selectedView)) {
      setSelectedView(views[0])
    }
  }, [triage.regressions, selectedView])

  React.useEffect(() => {
    if (autoOpenMatches === true && selectedView !== '') {
      setIsModalOpen(true)
    }
  }, [autoOpenMatches, selectedView])

  // The only place matches are fetched, so opening the dialog issues one
  // request. Aborting in cleanup keeps a response for a view that is no
  // longer selected from resetting the selection or filters made since.
  const potentialMatchesUrl = triage.links.potential_matches
  React.useEffect(() => {
    if (!isModalOpen || selectedView === '') {
      return
    }
    const controller = new AbortController()
    const { signal } = controller
    setIsLoading(true)
    fetch(`${potentialMatchesUrl}?view=${encodeURIComponent(selectedView)}`, {
      signal,
    })
      .then((response) => {
        if (response.status !== 200) {
          throw new Error('API server returned ' + response.status)
        }
        return response.json()
      })
      .then((matches) => {
        // The body can finish parsing just before an abort, so check again.
        if (signal.aborted) return
        console.log('Potential matching regressions:', matches)
        if (matches && matches.length > 0) {
          const sortedMatches = matches.sort(
            (a, b) => b.confidence_level - a.confidence_level
          )
          setPotentialMatches(sortedMatches || [])
        }
        setSelectedRegressions([])
        setFilterSimilarNames(true)
        setFilterOverlappingJobRuns(true)
        setFilterAlreadyTriaged(false)
      })
      .catch((error) => {
        if (signal.aborted) return
        console.error('Error finding potential matches:', error)
        setMessage('Error finding potential matches: ' + error.toString())
      })
      .finally(() => {
        if (!signal.aborted) setIsLoading(false)
      })
    return () => {
      controller.abort()
      setIsLoading(false)
    }
  }, [selectedView, isModalOpen, potentialMatchesUrl])

  const setRegressionSelected = React.useCallback((regressionId, checked) => {
    setSelectedRegressions((selected) => {
      const others = selected.filter((id) => id !== regressionId)
      return checked ? [...others, regressionId] : others
    })
  }, [])

  const selectionContext = React.useMemo(
    () => ({ selectedRegressions, setRegressionSelected }),
    [selectedRegressions, setRegressionSelected]
  )

  const handleCloseModal = () => {
    setIsModalOpen(false)
    setAutoOpenMatches(undefined)
  }

  const linkSelectedRegressions = () => {
    if (selectedRegressions.length === 0) {
      setMessage('No regressions selected')
      return
    }

    setIsLinking(true)

    // Update triage with selected regressions
    const updatedTriage = {
      ...triage,
      regressions: [
        ...triage.regressions,
        ...selectedRegressions.map((id) => ({ id: Number(id) })),
      ],
    }

    fetch(triage.links.self, {
      method: 'PUT',
      body: JSON.stringify(updatedTriage),
    })
      .then((response) => {
        if (!response.ok) {
          throw new Error('Failed to link regressions: ' + response.status)
        }
        setIsLinking(false)
        setSelectedRegressions([])
        setIsModalOpen(false)
        setAutoOpenMatches(undefined)
        setLinkingComplete(true)
      })
      .catch((error) => {
        console.error('Error linking regressions:', error)
        setMessage('Error linking regressions: ' + error.message)
        setIsLinking(false)
      })
  }

  const filteredMatches = React.useMemo(() => {
    let matches = potentialMatches

    // Filter out matches already triaged (unless filter is enabled)
    if (!filterAlreadyTriaged) {
      matches = matches.filter((match) => {
        const triages = match.regressed_test?.regression?.triages || []
        return triages.length === 0
      })
    }

    // Apply similarity filters
    if (filterSimilarNames && filterOverlappingJobRuns) {
      return matches
    }

    return matches.filter((match) => {
      const hasSimilarNames =
        match.similarly_named_tests && match.similarly_named_tests.length > 0
      const hasOverlappingJobRuns =
        match.overlapping_job_runs && match.overlapping_job_runs.length > 0

      if (!filterSimilarNames && !filterOverlappingJobRuns) {
        return false
      }
      if (filterSimilarNames && !filterOverlappingJobRuns) {
        return hasSimilarNames
      }
      if (!filterSimilarNames && filterOverlappingJobRuns) {
        return hasOverlappingJobRuns
      }

      return false
    })
  }, [
    potentialMatches,
    filterSimilarNames,
    filterOverlappingJobRuns,
    filterAlreadyTriaged,
  ])

  const columns = [
    {
      field: 'triage',
      headerName: 'Triage',
      flex: 4,
      sortable: false,
      filterable: false,
      disableColumnMenu: true,
      renderCell: (params) => (
        <MatchSelectCheckbox
          regressionId={params.row.regressed_test.regression.id}
        />
      ),
    },
    {
      field: 'test_name',
      headerName: 'Test Name',
      flex: 60,
      valueGetter: (value, row) => {
        return row.regressed_test.test_name
      },
      renderCell: (param) => <div className="test-name">{param.value}</div>,
    },
    {
      field: 'release',
      headerName: 'Release',
      flex: 4,
      valueGetter: (value, row) => {
        return row.regressed_test.regression.release
      },
      renderCell: (param) => <div className="test-name">{param.value}</div>,
    },
    {
      field: 'variants',
      headerName: 'Variants',
      flex: 40,
      valueGetter: (value, row) => {
        const variants = row.regressed_test.regression.variants
        if (variants && Array.isArray(variants)) {
          return variants.join(', ')
        }
        return variants || ''
      },
      renderCell: (param) => <div className="test-name">{param.value}</div>,
    },
    {
      field: 'opened',
      headerName: 'Regressed Since',
      type: 'date',
      flex: 12,
      valueGetter: (value, row) => {
        const opened = row.regressed_test.regression.opened
        if (!opened) {
          return null
        }
        return new Date(opened)
      },
      renderCell: (param) => (
        <div className="regressed-since">
          {param.value ? relativeTime(param.value, new Date()) : ''}
        </div>
      ),
    },
    {
      field: 'regression_id',
      headerName: 'Regression ID',
      flex: 8,
      valueGetter: (value, row) => {
        return row.regressed_test.regression.id
      },
      renderCell: (param) => <div>{param.value}</div>,
    },
    {
      field: 'status',
      headerName: 'Status',
      flex: 4,
      valueGetter: (value, row) => {
        const regressedTest = row.regressed_test
        const viewToUse = selectedView || view
        const testDetailsUrl = generateTestDetailsReportLink(
          regressedTest,
          viewToUse
        )

        return {
          status: regressedTest.status || 0,
          explanations: regressedTest.explanations || [],
          url: testDetailsUrl,
        }
      },
      renderCell: (params) => (
        <CenteredFlexCell>
          {params.value.url ? (
            <a
              href={params.value.url}
              target="_blank"
              rel="noopener noreferrer"
            >
              <CompSeverityIcon
                status={params.value.status}
                explanations={params.value.explanations}
              />
            </a>
          ) : (
            <CompSeverityIcon
              status={params.value.status}
              explanations={params.value.explanations}
            />
          )}
        </CenteredFlexCell>
      ),
    },
    {
      field: 'confidence_level',
      headerName: (
        <Tooltip
          title={
            'Confidence Level (1-10) - Higher values indicate higher likelihood of matching based on: Overlapping failed job runs (shared prow job runs between regressions), Similar test names (edit distance scoring)'
          }
          arrow
          placement="top"
        >
          <span>Confidence</span>
        </Tooltip>
      ),
      flex: 6,
      renderCell: (params) => {
        const row = params.row
        const similarlyNamedCount = row.similarly_named_tests
          ? row.similarly_named_tests.length
          : 0
        const sharedJobRunCount = row.overlapping_job_runs
          ? row.overlapping_job_runs.reduce(
              (sum, o) => sum + (o.shared_job_run_ids?.length || 0),
              0
            )
          : 0

        const tooltipContent = (
          <div>
            <div>Match Breakdown:</div>
            <div>• Similarly Named Tests: {similarlyNamedCount}</div>
            <div>• Shared Job Runs: {sharedJobRunCount}</div>
          </div>
        )

        return (
          <Tooltip title={tooltipContent} arrow placement="top">
            <ConfidenceCell>{params.value}</ConfidenceCell>
          </Tooltip>
        )
      },
    },
  ]

  const hasActiveViews = availableViews.length > 0
  const buttonDisabled = isLoading || !hasActiveViews

  return (
    <Fragment>
      <Tooltip
        title={
          hasActiveViews
            ? ''
            : 'All regressions have rolled off; no active views available for matching'
        }
      >
        <span
          tabIndex={buttonDisabled ? 0 : -1}
          aria-label={
            buttonDisabled && !hasActiveViews
              ? 'All regressions have rolled off; no active views available for matching'
              : undefined
          }
        >
          <Button
            onClick={() => setIsModalOpen(true)}
            variant="contained"
            color="primary"
            sx={{ margin: '10px 0' }}
            disabled={buttonDisabled}
          >
            {isLoading
              ? 'Finding Matches...'
              : 'Link Additional Matching Regressions'}
          </Button>
        </span>
      </Tooltip>

      <Dialog
        open={isModalOpen}
        onClose={handleCloseModal}
        maxWidth={false}
        slotProps={{
          paper: { sx: { width: '90%', maxWidth: 'none' } },
        }}
      >
        <DialogTitle>
          Potential Matching Regressions
          <CloseButton aria-label="close" onClick={handleCloseModal}>
            <Close />
          </CloseButton>
        </DialogTitle>
        <DialogContent>
          {isLoading ? (
            <LoadingContent>
              <CircularProgress />
              <Typography sx={{ mt: 2 }}>
                Loading potential matches...
              </Typography>
            </LoadingContent>
          ) : (
            <>
              <FilterBar>
                <FilterSection>
                  <FormControl size="small" sx={{ minWidth: 150 }}>
                    <InputLabel>View</InputLabel>
                    <Select
                      value={selectedView}
                      label="View"
                      onChange={(event) => setSelectedView(event.target.value)}
                      disabled={availableViews.length <= 1}
                    >
                      {availableViews.map((viewOption) => (
                        <MenuItem key={viewOption} value={viewOption}>
                          {viewOption}
                        </MenuItem>
                      ))}
                    </Select>
                  </FormControl>
                </FilterSection>
                <FilterSection>
                  <Typography sx={{ mr: 1, fontWeight: 'bold' }}>
                    Filter by:
                  </Typography>
                  <FilterFormGroup>
                    <FormControlLabel
                      control={
                        <Checkbox
                          checked={filterSimilarNames}
                          onChange={(e) =>
                            setFilterSimilarNames(e.target.checked)
                          }
                        />
                      }
                      label={`Similar Names (${
                        potentialMatches.filter(
                          (m) => m.similarly_named_tests?.length > 0
                        ).length
                      })`}
                    />
                    <FormControlLabel
                      control={
                        <Checkbox
                          checked={filterOverlappingJobRuns}
                          onChange={(e) =>
                            setFilterOverlappingJobRuns(e.target.checked)
                          }
                        />
                      }
                      label={`Overlapping Job Runs (${
                        potentialMatches.filter(
                          (m) => m.overlapping_job_runs?.length > 0
                        ).length
                      })`}
                    />
                    <FormControlLabel
                      control={
                        <Checkbox
                          checked={filterAlreadyTriaged}
                          onChange={(e) =>
                            setFilterAlreadyTriaged(e.target.checked)
                          }
                        />
                      }
                      label={`Already Triaged (${
                        potentialMatches.filter(
                          (m) =>
                            m.regressed_test?.regression?.triages?.length > 0
                        ).length
                      })`}
                    />
                  </FilterFormGroup>
                </FilterSection>
              </FilterBar>
              <SelectedRegressionsContext.Provider value={selectionContext}>
                <DataGrid
                  rows={filteredMatches}
                  columns={columns}
                  slots={{ toolbar: GridToolbar }}
                  getRowId={(row) => row.regressed_test.regression.id}
                  autoHeight
                  rowHeight={80}
                  initialState={{
                    pagination: { paginationModel: { pageSize: 10 } },
                  }}
                  pageSizeOptions={[10, 25, 50]}
                  disableRowSelectionOnClick
                  slotProps={{
                    toolbar: {
                      columns: columns,
                    },
                  }}
                />
              </SelectedRegressionsContext.Provider>
            </>
          )}
        </DialogContent>
        <DialogActions sx={{ justifyContent: 'flex-start' }}>
          <Button
            onClick={linkSelectedRegressions}
            disabled={selectedRegressions.length === 0 || isLinking}
            variant="contained"
            color="primary"
          >
            {isLinking
              ? 'Linking...'
              : `Add ${
                  selectedRegressions.length > 0
                    ? `(${selectedRegressions.length})`
                    : ''
                } to Triage`}
          </Button>
          <Button onClick={handleCloseModal} color="secondary">
            Close
          </Button>
        </DialogActions>
      </Dialog>
    </Fragment>
  )
}

TriagePotentialMatches.propTypes = {
  triage: PropTypes.object.isRequired,
  setMessage: PropTypes.func.isRequired,
  setLinkingComplete: PropTypes.func.isRequired,
}
