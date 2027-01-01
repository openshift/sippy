package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLoadersRequiringReleaseConfigs(t *testing.T) {
	tests := []struct {
		name    string
		loaders []string
		want    bool
	}{
		{name: "ga-test-status only", loaders: []string{"ga-test-status"}},
		{name: "release-definitions and ga-test-status", loaders: []string{"release-definitions", "ga-test-status"}},
		{name: "loaders that query their own data", loaders: []string{"jira", "github", "bugs", "test-mapping"}},
		{name: "prow needs release configs", loaders: []string{"ga-test-status", "prow"}, want: true},
		{name: "releases needs release configs", loaders: []string{"releases"}, want: true},
		{name: "feature-gates needs release configs", loaders: []string{"feature-gates"}, want: true},
		{name: "regression cache needs release configs", loaders: []string{"regression-cache"}, want: true},
		{name: "legacy regression tracker needs release configs", loaders: []string{"regression-tracker"}, want: true},
		{name: "component readiness cache needs release configs", loaders: []string{"component-readiness-cache"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, loadersRequiringReleaseConfigs(tt.loaders))
		})
	}
}
