package sippyserver

const (
	// Whether this instance of sippy is capable of displaying OpenShift-releated data. This
	// is basically always since we don't have a kube Sippy anymore.
	OpenshiftCapability = "openshift_releases"

	// LocalDB is whether we have a local DB client (currently postgres)
	LocalDBCapability = "local_db"

	// BuildclusterCapability is whether we have build cluster health data.
	BuildClusterCapability = "build_clusters"

	// ComponentReadiness capability is whether this sippy instance is configured for Component Readiness
	ComponentReadinessCapability = "component_readiness"

	// WriteEndpointsCapability is whether we have enabled write APIs on this server.
	WriteEndpointsCapability = "write_endpoints"

	// DisruptionScanCapability is whether this server serves the disruption scan, enabled with
	// --disruption-scan-config so only authenticated deployments pay for its BigQuery queries.
	DisruptionScanCapability = "disruption_scan"

	// DisruptionEpisodesCapability identifies the opt-in PostgreSQL episode API independently of BigQuery.
	DisruptionEpisodesCapability = "disruption_episodes"
)
