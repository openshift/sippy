---
name: sippy-ga-release-steps
description: "Perform release GA follow-up steps"
input: [release]
---

# GA Release Steps

This command performs follow-up work when a release goes GA.

## Arguments

- `[release]`: Release version that has gone GA (for example, `5.0`)

If the argument is not provided, prompt the user interactively.

## Workflow

1. **Check for the release GA date**
   - Check the requested release metadata for a GA date.
   - If the release does not have a GA date, inform the user that the GA date must be set, then stop.
   - Compare the GA date with the current UTC date.
   - If the GA date is more than one day in the future, notify the user of the GA date and ask the user to confirm that they want to proceed.
   - If the user does not confirm, stop.
   - Otherwise, continue to the next step.

2. **Update GA release views**
   - Run `.agents/skills/sippy-update-ga-release-views/SKILL.md` with the requested release.

3. **Update GA release configuration**
   - Run `.agents/skills/sippy-update-ga-release-config/SKILL.md` with the requested release.
