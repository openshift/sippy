package sippyserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"cloud.google.com/go/civil"
	log "github.com/sirupsen/logrus"

	"github.com/openshift/sippy/pkg/api"
	"github.com/openshift/sippy/pkg/disruptionscan"
)

// disruptionScanPath is the REST path of the disruption scan.
const disruptionScanPath = "/api/disruption/scan"

// disruptionScanCapabilities limits the route to servers started with --disruption-scan-config, so
// public Sippy neither serves it (cached or not) nor advertises it in /api.
var disruptionScanCapabilities = []string{ComponentReadinessCapability, DisruptionScanCapability}

// disruptionScanRunner runs disruption scans; *disruptionscan.Scanner implements it.
type disruptionScanRunner interface {
	Scan(ctx context.Context, req disruptionscan.Request) (disruptionscan.Scan, error)
}

// SetDisruptionScanner enables the disruption scan endpoint. Called during server setup when
// --disruption-scan-config is set and BigQuery is available.
func (s *Server) SetDisruptionScanner(scanner disruptionScanRunner) {
	s.disruptionScanner = scanner
}

// parseDisruptionScanRequest reads the as_of and release query parameters.
func parseDisruptionScanRequest(query url.Values) (disruptionscan.Request, error) {
	var req disruptionscan.Request
	if raw := query.Get("as_of"); raw != "" {
		d, err := civil.ParseDate(raw)
		if err != nil {
			return req, fmt.Errorf("as_of must be a date in YYYY-MM-DD format")
		}
		req.AsOf = &d
	}
	req.Release = query.Get("release")
	return req, nil
}

// disruptionScanLinks builds HATEOAS links: the scan itself, the current scan, and replays of the
// neighboring report dates. Links are root-relative so they never trust the request's Host header.
func disruptionScanLinks(req disruptionscan.Request, scan disruptionscan.Scan, today civil.Date) disruptionscan.Links {
	link := func(asOf *civil.Date) string {
		q := url.Values{}
		if asOf != nil {
			q.Set("as_of", asOf.String())
		}
		if req.Release != "" {
			q.Set("release", req.Release)
		}
		if len(q) == 0 {
			return disruptionScanPath
		}
		return disruptionScanPath + "?" + q.Encode()
	}
	links := disruptionscan.Links{
		"self":    link(req.AsOf),
		"current": link(nil),
	}
	if scan.ReportDate != nil {
		previous := scan.ReportDate.AddDays(-1)
		links["previous_report"] = link(&previous)
		if next := scan.ReportDate.AddDays(1); scan.Replay && !next.After(today) {
			links["next_report"] = link(&next)
		}
	}
	return links
}

func (s *Server) jsonDisruptionScan(w http.ResponseWriter, req *http.Request) {
	scanReq, err := parseDisruptionScanRequest(req.URL.Query())
	if err != nil {
		typedFailureResponse(w, http.StatusBadRequest, ParameterInvalid, "as_of", err.Error())
		return
	}
	if s.disruptionScanner == nil {
		failureResponse(w, http.StatusNotImplemented, "the disruption scan requires --disruption-scan-config and BigQuery configuration")
		return
	}

	scan, err := s.disruptionScanner.Scan(req.Context(), scanReq)
	if err != nil {
		var reqErr *disruptionscan.RequestError
		if errors.As(err, &reqErr) {
			failureResponse(w, http.StatusBadRequest, reqErr.Error())
			return
		}
		log.WithError(err).Error("error running disruption scan")
		failureResponse(w, http.StatusInternalServerError, "error running disruption scan")
		return
	}
	scan.Links = disruptionScanLinks(scanReq, scan, civil.DateOf(time.Now().UTC()))
	if s.hasCapabilities(episodeReadCapabilities) {
		scan.Links["episodes"] = disruptionEpisodesPath
	}
	// Encoding before the status is written lets an unencodable scan return a 500 rather than a
	// truncated 200.
	body, err := json.Marshal(scan)
	if err != nil {
		log.WithError(err).Error("error encoding disruption scan")
		failureResponse(w, http.StatusInternalServerError, "error encoding disruption scan")
		return
	}
	api.RespondWithJSON(http.StatusOK, w, string(body))
}
