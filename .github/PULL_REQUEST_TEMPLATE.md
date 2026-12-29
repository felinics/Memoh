## Summary

<!-- Lead with one sentence stating the final net change against main and link related issues (e.g. Closes #123). For multi-part changes, add short What-first bullets below. Do not narrate splitting history or earlier drafts (put draft/review context in PR comments). -->

- **<short summary of change>**: <behavioral or boundary outcome>

## AI Assistance & Ownership

<!-- Choose one value (plain text, do NOT use checkboxes): None | Partial (<tool>) | Agent-authored (<tool>).
By submitting this PR, you confirm you understand every line changed and take full responsibility for review and maintenance. -->
- **AI Assistance**: `None | Partial (<tool>) | Agent-authored (<tool>)`

## Review Map

### Start here

<!-- Lead each item with the decision or invariant to inspect, and place every repo-relative file path on its own indented sub-bullet below (one file path per line). Delete inapplicable sections or lines. -->
1. **<short review focus>**: <decision or invariant to check>.
   - `<path/to/key_file>`
2. **<short review focus>**: <decision or invariant to check>.
   - `<path/to/key_file>`

### Impact & rollback

<!-- Note any migration, RLS, config, or API impact; delete this section if not applicable. -->
- **Blast radius**: <affected modules, schemas, or APIs>
- **Rollback**: <kill switch or forward-fix plan>

## Verification

<!-- Record actual observed results, including CI checks or only checks executed locally. If no local commands were run, state "No local checks run" with the CI status and omit the collapsible command block below; never fabricate unrun commands or report an unverified commit as passed. Put long EXPLAIN/logs in <details> blocks. -->
**Verified at**: `<7-char HEAD SHA>`

- **<what was verified and result>**: <scope and key observations>
- **Uncovered scope**: <none | exact uncovered scope>

<details>
<summary>Reproduction commands</summary>

```sh
# Exact commands executed and passed locally (omit this block if relying on CI with no local checks run)
```

</details>
