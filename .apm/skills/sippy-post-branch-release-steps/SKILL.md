---
name: sippy-post-branch-release-steps
description: "Perform post-branch release follow-up steps"
input: [release]
---

# Post-Branch Release Steps

This command performs follow-up work after a new release branches.

## Arguments

- `[release]`: Release version that has been branched (for example, `5.1`)

If the argument is not provided, prompt the user interactively.

## Workflow

1. **Check the release development start date**
   - Query Sippy release data for the requested release.
   - Confirm that `dates.<release>.development_start` contains a date.
   - If the development start date is missing, inform the user that it must be set.
   - If the development start date is later than the current date, inform the user that it may need to be updated.
   - If the development start date is on or before the current date, continue.

2. **Validate CI and nightly payload configurations**
   - Determine the previous release from Sippy release metadata using `release_attrs.<release>.previous_release`.
   - Obtain or update a checkout of `openshift/release`.
   - Inspect `core-services/release-controller/_releases/release-ocp-<release>-ci.json` and `release-ocp-<release>.json` for CI and nightly payloads, along with architecture-specific configurations expected from the previous release.
   - Verify the expected configurations exist, parse as JSON, and have stream names, publish tags, and release references appropriate for the requested release.
   - Review all verification entries, including optional and aggregated jobs. Confirm referenced Prow jobs exist and that release-specific jobs target the requested release by checking their generated definitions and corresponding ci-operator configurations.
   - For minor upgrade jobs, verify the effective upgrade source uses the previous release and the intended stream (`ci`, `nightly`, or an explicitly configured stable source). Check `upgradeFrom`, `upgradeFromRelease`, and especially `upgradeFromRelease.candidate.version` and `.stream`; controller overrides can select a stale source even when the Prow job name and ci-operator defaults are correct.
   - For micro upgrade jobs, verify the source remains in the requested release's stream. Evaluate intentional multi-release upgrade paths against their job configuration rather than changing every older-release reference.
   - Compare verification coverage and aggregation settings (`aggregatedProwJob`, `analysisJobCount`, and `multiJobAnalysis`) semantically with the previous release, accounting for intended release-specific differences.
   - Successful branching should already produce correct configurations. Report each stream as valid, missing, or misconfigured, with file paths, affected verification entries, and actual versus expected values for discrepancies. Continue the remaining follow-up steps; this validation does not require a configuration change or repair PR when everything is correct.
   - Use [openshift/release#90617](https://github.com/openshift/release/pull/90617) as an example of a branching defect to catch: a 5.2 CI Azure minor-upgrade verifier still selected candidate version `5.0` despite its job expecting `5.1`. Check both CI and nightly configurations for this class of stale override, not only the Azure verifier.

3. **Check for existing release views**
   - Inspect `config/views.yaml` for views where `sample_release.release` equals the requested release.
   - If any views exist, report the existing views to the user, skip the Generate release views step, and continue with finding missing variant periodics.
   - Only run the Generate release views step if no views exist for the requested release.

4. **Generate release views**
   - Run `.agents/skills/sippy-generate-release-views/SKILL.md`.

5. **Find missing variant periodics**
   - In the `openshift/release` checkout, run `/find-missing-variant-periodics <previous_release> <release>` using the previous release determined above.
   - The command is read-only and automatically excludes `ci-operator/config/openshift-priv/`.
   - Review and report the missing periodic configurations; do not migrate them as part of this step.
