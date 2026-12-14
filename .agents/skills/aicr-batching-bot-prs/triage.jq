# Prints one tab-separated triage row per bot PR from `gh pr list --json`
# output: number, branch, stability-days state, review decision, auto-merge
# state, highest update type, changed files. The update type is derived from every
# "`from` → `to`" pair in the PR body, so it works for Renovate's group tables,
# which carry no Update column.
def kind($a; $b):
  ($a | ltrimstr("v") | split(".")) as $x
  | ($b | ltrimstr("v") | split(".")) as $y
  | if ($x | length) < 2 or ($y | length) < 2 then "digest"
    elif $x[0] != $y[0] then "major"
    elif $x[1] != $y[1] then "minor"
    else "patch" end;
def rank: {"major": 3, "minor": 2, "patch": 1, "digest": 0}[.];
.[] | [
  "#\(.number)",
  .headRefName,
  ([.statusCheckRollup[] | select((.context // .name) == "renovate/stability-days")
    | (.state // .conclusion)][0] // "NONE"),
  .reviewDecision,
  (if .autoMergeRequest then "armed" else "-" end),
  ([.body | scan("`([^`]+)` → `([^`]+)`") | kind(.[0]; .[1])]
    | max_by(rank) // "unknown"),
  ([.files[].path] | join(","))
] | @tsv
