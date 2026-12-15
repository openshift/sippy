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

2. **Check for existing release views**
   - Inspect `config/views.yaml` for views where `sample_release.release` equals the requested release.
   - If any views exist, report the existing views to the user, skip the Generate release views step, and continue with finding missing variant periodics.
   - Only run the Generate release views step if no views exist for the requested release.

3. **Generate release views**
   - Run `.agents/skills/sippy-generate-release-views/SKILL.md`.

4. **Find missing variant periodics**
   - Determine the previous release from Sippy release metadata using `release_attrs.<release>.previous_release`.
   - Obtain or update a checkout of `openshift/release`.
   - In that checkout, run `/find-missing-variant-periodics <previous_release> <release>`.
   - The command is read-only and automatically excludes `ci-operator/config/openshift-priv/`.
   - Review and report the missing periodic configurations; do not migrate them as part of this step.
