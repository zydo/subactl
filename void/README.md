# Void runs of round 7

Runs that no longer describe the code, kept because the docs and commit
messages cite them. Which run is which, and why it is void, is in
`round-7/README.md` and `round-7-h4/README.md` on main.

- `round-7/B-max-wedged`: logs only; B-max before `--shrunk-refuses`,
  every child refused `capacity_shrunk`.
- `round-7/B-max-before-headroom`, `round-7/C-max-before-headroom`: the
  first version of `--shrunk-refuses top`, which admitted children however
  little memory was free.
- `round-7/A4-round7-run1`: A4 counting supervisors as workers.
- `round-7-h4/B-max-first-version`, `round-7-h4/B-max-second-version`: one
  run each with the first two versions of `--shrunk-refuses top`, in which
  the safety net ended 50 and 47 leases.
