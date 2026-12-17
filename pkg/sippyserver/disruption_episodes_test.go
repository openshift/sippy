package sippyserver

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/openshift/sippy/pkg/disruptionepisodes"
)

// TestEpisodeFilters covers the translation from query parameters to store filters.
func TestEpisodeFilters(t *testing.T) {
	for _, test := range []struct {
		name, query string
		want        disruptionepisodes.Filters
	}{
		{"defaults", "", disruptionepisodes.Filters{Limit: 100}},
		{"all filters", "release=4.22&state=open&backend=api&verdict=noise&needs_investigation=true&limit=10&offset=3",
			disruptionepisodes.Filters{Release: "4.22", State: disruptionepisodes.Open, Backend: "api", Verdict: "noise", NeedsInvestigation: true, Limit: 10, Offset: 3}},
		{"invalid page size", "limit=501", disruptionepisodes.Filters{}},
		{"invalid offset", "offset=-1", disruptionepisodes.Filters{}},
		{"invalid view", "needs_investigation=maybe", disruptionepisodes.Filters{}},
		{"invalid state", "state=unrecognized", disruptionepisodes.Filters{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			query, err := url.ParseQuery(test.query)
			require.NoError(t, err)
			filters, err := episodeFilters(query)
			if test.want.Limit == 0 {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, filters)
		})
	}
}

// TestEpisodeReadHandlersValidateRequests checks invalid filters and IDs without a store.
func TestEpisodeReadHandlersValidateRequests(t *testing.T) {
	server := &Server{}
	for _, test := range []struct {
		name, path, id, message string
		handler                 http.HandlerFunc
	}{
		{"invalid state", disruptionEpisodesPath + "?state=unknown", "", "invalid episode state", server.jsonDisruptionEpisodes},
		{"invalid id", disruptionEpisodesPath + "/bad-id", "bad-id", "invalid disruption episode id", server.jsonDisruptionEpisode},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			request = mux.SetURLVars(request, map[string]string{"id": test.id})
			response := httptest.NewRecorder()
			test.handler.ServeHTTP(response, request)
			assert.Equal(t, http.StatusBadRequest, response.Code)
			assert.Contains(t, response.Body.String(), test.message)
		})
	}
}

// TestEpisodeWriteHandlersValidateRequests checks authentication, delegation and decoding before any store call.
func TestEpisodeWriteHandlersValidateRequests(t *testing.T) {
	t.Setenv(devModeEnvVar, "")
	server := &Server{delegation: newDelegationResolver([]string{delegatorA})}
	for _, route := range []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{http.MethodPatch, disruptionEpisodesPath + "/1", server.jsonUpdateDisruptionEpisode},
		{http.MethodPost, disruptionEpisodesPath + "/1/investigations", server.jsonRecordDisruptionInvestigation},
	} {
		for _, test := range []struct {
			name, principal, actingFor, body, message string
			status                                    int
		}{
			{"unauthenticated", "", "jane", `{}`, "authentication is required", http.StatusUnauthorized},
			{"missing delegated user", delegatorA, "", `{}`, actingForHeader + " is required", http.StatusBadRequest},
			{"delegated with unknown field", delegatorA, "jane", `{"unknown":true}`, "expected one valid JSON object", http.StatusBadRequest},
			{"direct with multiple JSON values", "jane", "", `{} {}`, "expected one valid JSON object", http.StatusBadRequest},
		} {
			t.Run(route.method+"/"+test.name, func(t *testing.T) {
				request := httptest.NewRequest(route.method, route.path, strings.NewReader(test.body))
				request = mux.SetURLVars(request, map[string]string{"id": "1"})
				request.Header.Set(forwardedUserHeader, test.principal)
				request.Header.Set(actingForHeader, test.actingFor)
				response := httptest.NewRecorder()
				server.delegation.withRequestIdentity(route.handler).ServeHTTP(response, request)
				assert.Equal(t, test.status, response.Code)
				assert.Contains(t, response.Body.String(), test.message)
			})
		}
	}
}

// TestEpisodeActorUsesDelegatedIdentity verifies that episode writes use the resolved user, not the principal.
func TestEpisodeActorUsesDelegatedIdentity(t *testing.T) {
	t.Setenv(devModeEnvVar, "")
	request := httptest.NewRequest(http.MethodPatch, disruptionEpisodesPath+"/1", nil)
	request.Header.Set(forwardedUserHeader, delegatorA)
	request.Header.Set(actingForHeader, "jane")
	response := httptest.NewRecorder()
	handler := newDelegationResolver([]string{delegatorA}).withRequestIdentity(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		actor, ok := episodeActor(w, req)
		require.True(t, ok)
		assert.Equal(t, "jane", actor)
		w.WriteHeader(http.StatusNoContent)
	}))
	handler.ServeHTTP(response, request)
	assert.Equal(t, http.StatusNoContent, response.Code)
}

// TestEpisodeError checks the HTTP boundary for store failures without a database.
func TestEpisodeError(t *testing.T) {
	for _, test := range []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{"invalid input", disruptionepisodes.InvalidInput("invalid evidence"), http.StatusBadRequest, "invalid evidence"},
		{"not found", gorm.ErrRecordNotFound, http.StatusNotFound, "disruption episode not found"},
		{"unexpected failure", errors.New("internal storage error"), http.StatusInternalServerError, "disruption episode request failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			episodeError(response, test.err)
			assert.Equal(t, test.status, response.Code)
			assert.Contains(t, response.Body.String(), test.message)
			assert.NotContains(t, response.Body.String(), "internal storage error")
		})
	}
}
