# Notes of the comparison

- **Commit:** `f49a10aefd49fb133eb1d4ee1612e55e67993ac5`, "feat: add comparison runner and delay test (Phase 4, Session 3)". Read from Git's own text log, not typed in by the user.
- **Programs:** all four built once from that commit, before `delay-short-1`. Their SHA-256 hashes are in every `run-*.json` file.
- **Order:** as printed by `compare list`. The runs were started one after another by a script that looked at validity and never at the numbers.
- **Files:** `run-<name>.json` is the record of one run. The file named in it as `result_file` holds what the load generator measured.
