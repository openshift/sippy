package sippyserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"

	"github.com/gorilla/mux"
	log "github.com/sirupsen/logrus"
	"gorm.io/gorm"

	"github.com/openshift/sippy/pkg/api"
	"github.com/openshift/sippy/pkg/disruptionepisodes"
	"github.com/openshift/sippy/pkg/disruptionscan"
)

// disruptionEpisodesPath is the stable collection URL shared by clients.
const disruptionEpisodesPath = "/api/disruption/episodes"

// Episode capabilities gate both API discovery and requests, independently of the metric export.
var (
	episodeReadCapabilities  = []string{DisruptionScanCapability, LocalDBCapability}
	episodeWriteCapabilities = []string{DisruptionScanCapability, LocalDBCapability, WriteEndpointsCapability}
)

// episodeRecord adds navigation without persisting API-only fields.
type episodeRecord struct {
	disruptionepisodes.Episode
	Links disruptionscan.Links `json:"links"`
}

// episodeLinks links one episode to the collection and enabled mutations.
func (s *Server) episodeLinks(id uint64) disruptionscan.Links {
	path := fmt.Sprintf("%s/%d", disruptionEpisodesPath, id)
	links := disruptionscan.Links{"self": path, "episodes": disruptionEpisodesPath}
	if s.hasCapabilities(episodeWriteCapabilities) {
		links["update"] = path
		links["record_investigation"] = path + "/investigations"
	}
	return links
}

// episodeFilters validates list controls and translates them to the store's exact-match filters.
func episodeFilters(query url.Values) (disruptionepisodes.Filters, error) {
	filters := disruptionepisodes.Filters{
		Release: query.Get("release"), Verdict: query.Get("verdict"), Backend: query.Get("backend"),
		State: disruptionepisodes.State(query.Get("state")), Limit: 100,
	}
	if filters.State != "" && !filters.State.Valid() {
		return filters, fmt.Errorf("invalid episode state")
	}
	if flag := query.Get("needs_investigation"); flag != "" {
		if flag != "true" && flag != "false" {
			return filters, fmt.Errorf("needs_investigation must be true or false")
		}
		filters.NeedsInvestigation = flag == "true"
	}
	if raw := query.Get("limit"); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 500 {
			return filters, fmt.Errorf("limit must be between 1 and 500")
		}
		filters.Limit = limit
	}
	if raw := query.Get("offset"); raw != "" {
		offset, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || offset < 0 {
			return filters, fmt.Errorf("offset must be a nonnegative integer (at most 2147483647)")
		}
		filters.Offset = int(offset)
	}
	return filters, nil
}

// jsonDisruptionEpisodes returns a page of episodes and links that preserve the active filters.
func (s *Server) jsonDisruptionEpisodes(w http.ResponseWriter, req *http.Request) {
	query := req.URL.Query()
	filters, err := episodeFilters(query)
	if err != nil {
		failureResponse(w, http.StatusBadRequest, err.Error())
		return
	}
	pageSize := filters.Limit
	filters.Limit++
	episodes, err := disruptionepisodes.NewStore(s.db.DB).List(req.Context(), filters)
	if err != nil {
		episodeError(w, err)
		return
	}
	links := disruptionscan.Links{"self": req.URL.RequestURI(), "scan": disruptionScanPath}
	if len(episodes) > pageSize {
		query.Set("offset", strconv.Itoa(filters.Offset+pageSize))
		links["next"] = disruptionEpisodesPath + "?" + query.Encode()
		episodes = episodes[:pageSize]
	}
	records := make([]episodeRecord, 0, len(episodes))
	for _, episode := range episodes {
		records = append(records, episodeRecord{Episode: episode, Links: s.episodeLinks(episode.ID)})
	}
	api.RespondWithJSON(http.StatusOK, w, struct {
		Episodes []episodeRecord      `json:"episodes"`
		Links    disruptionscan.Links `json:"links"`
	}{records, links})
}

// jsonDisruptionEpisode returns an episode with its investigation and scan history.
func (s *Server) jsonDisruptionEpisode(w http.ResponseWriter, req *http.Request) {
	id, ok := episodeID(w, req)
	if !ok {
		return
	}
	detail, err := disruptionepisodes.NewStore(s.db.DB).Get(req.Context(), id)
	if err != nil {
		episodeError(w, err)
		return
	}
	api.RespondWithJSON(http.StatusOK, w, struct {
		disruptionepisodes.Detail
		Links disruptionscan.Links `json:"links"`
	}{detail, s.episodeLinks(id)})
}

// episodeID validates the path before any database request.
func episodeID(w http.ResponseWriter, req *http.Request) (uint64, bool) {
	id, err := strconv.ParseUint(mux.Vars(req)["id"], 10, 63)
	if err != nil || id == 0 {
		failureResponse(w, http.StatusBadRequest, "invalid disruption episode id")
		return 0, false
	}
	return id, true
}

// episodeActor requires an authenticated or middleware-resolved delegated identity.
func episodeActor(w http.ResponseWriter, req *http.Request) (string, bool) {
	actor := getUserForRequest(req)
	if actor == "" {
		failureResponse(w, http.StatusUnauthorized, "authentication is required to change disruption episodes")
		return "", false
	}
	return actor, true
}

// decodeEpisodeBody limits mutation size and disallows unknown fields outside the opaque payload.
func decodeEpisodeBody(w http.ResponseWriter, req *http.Request, target any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err == nil && errors.Is(decoder.Decode(new(json.RawMessage)), io.EOF) {
		return true
	}
	failureResponse(w, http.StatusBadRequest, "expected one valid JSON object of at most 1 MiB")
	return false
}

// jsonRecordDisruptionInvestigation stores the caller's evidence without requiring a Jira issue.
func (s *Server) jsonRecordDisruptionInvestigation(w http.ResponseWriter, req *http.Request) {
	actor, ok := episodeActor(w, req)
	if !ok {
		return
	}
	id, ok := episodeID(w, req)
	var input disruptionepisodes.InvestigationInput
	if !ok || !decodeEpisodeBody(w, req, &input) {
		return
	}
	item, err := disruptionepisodes.NewStore(s.db.DB).RecordInvestigation(req.Context(), id, input, actor)
	if err != nil {
		episodeError(w, err)
		return
	}
	log.WithFields(log.Fields{"episode_id": id, "investigation_id": item.ID, "actor": actor}).Info("recorded disruption investigation")
	api.RespondWithJSON(http.StatusOK, w, struct {
		disruptionepisodes.Investigation
		Links disruptionscan.Links `json:"links"`
	}{item, disruptionscan.Links{"episode": s.episodeLinks(id)["self"]}})
}

// jsonUpdateDisruptionEpisode changes lifecycle state or Jira association.
func (s *Server) jsonUpdateDisruptionEpisode(w http.ResponseWriter, req *http.Request) {
	actor, ok := episodeActor(w, req)
	if !ok {
		return
	}
	id, ok := episodeID(w, req)
	var input disruptionepisodes.UpdateInput
	if !ok || !decodeEpisodeBody(w, req, &input) {
		return
	}
	if err := disruptionepisodes.NewStore(s.db.DB).Update(req.Context(), id, input, actor); err != nil {
		episodeError(w, err)
		return
	}
	log.WithFields(log.Fields{"episode_id": id, "actor": actor}).Info("updated disruption episode")
	api.RespondWithJSON(http.StatusOK, w, struct {
		ID    uint64               `json:"id"`
		Links disruptionscan.Links `json:"links"`
	}{id, s.episodeLinks(id)})
}

// jsonApplyDisruptionScan forces the current all-release scan to update episodes, if not processed yet.
func (s *Server) jsonApplyDisruptionScan(w http.ResponseWriter, req *http.Request) {
	actor, ok := episodeActor(w, req)
	if !ok {
		return
	}
	scanReq, err := parseDisruptionScanRequest(req.URL.Query())
	if err != nil || scanReq.Release != "" {
		failureResponse(w, http.StatusBadRequest, "use a report date in YYYY-MM-DD format without a release filter to update episodes")
		return
	}
	source, ok := s.disruptionScanner.(disruptionepisodes.ReportSource)
	if !ok {
		failureResponse(w, http.StatusNotImplemented, "disruption episode updates require a configured scanner")
		return
	}
	result, err := disruptionepisodes.NewStore(s.db.DB).Run(req.Context(), source, true, scanReq.AsOf, actor)
	if err != nil {
		episodeError(w, err)
		return
	}
	api.RespondWithJSON(http.StatusOK, w, struct {
		disruptionepisodes.RunResult
		Links disruptionscan.Links `json:"links"`
	}{result, disruptionscan.Links{"self": disruptionScanPath, "episodes": disruptionEpisodesPath}})
}

// episodeError keeps dependency errors out of client responses.
func episodeError(w http.ResponseWriter, err error) {
	var invalid disruptionepisodes.InvalidInput
	switch {
	case errors.As(err, &invalid):
		failureResponse(w, http.StatusBadRequest, invalid.Error())
	case errors.Is(err, gorm.ErrRecordNotFound):
		failureResponse(w, http.StatusNotFound, "disruption episode not found")
	case errors.Is(err, disruptionepisodes.ErrReportGap):
		failureResponse(w, http.StatusConflict, disruptionepisodes.ErrReportGap.Error())
	default:
		log.WithError(err).Error("disruption episode request failed")
		failureResponse(w, http.StatusInternalServerError, "disruption episode request failed")
	}
}
