// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
// SPDX-License-Identifier: Apache-2.0

const fs = require('node:fs');

const reviewReminder = 'Read the full diff before approving. Approved runs execute this code ' +
  'in AICR CI. "No flags" means no screening rule fired and ci-safety passed on that commit, ' +
  'not that the PR is safe. Start with the flagged files, then look hardest at .github/, ' +
  'Makefile, .goreleaser.yaml, tools/, scripts, go.mod/go.sum and tests.';

// The check is defined in .coderabbit/pre-merge-checks/ci-safety.md. CodeRabbit
// names its check run "CodeRabbit / <identity hash>" and puts the definition's
// name in the output title.
const safetyCheckApp = 'coderabbitai';
const safetyCheckNamePrefix = 'CodeRabbit / ';
const safetyCheckTitle = 'CI safety';

// CodeRabbit publishes no check on a commit that adds no reviewable code, such
// as a merge from the base branch, so a head without one falls back to the
// newest earlier commit that has one. The walk is bounded to keep the
// scheduled run's API use small.
const earlierCommitLimit = 20;

// The compare API lists at most this many files, so a longer list may be
// missing a workflow edit.
const compareFileLimit = 300;

// Renovate's dependency PRs are landed through the aicr-batching-bot-prs
// skill, not by approving each one's CI. That skill takes PRs that
// github-actions[bot] opens from a renovate/ branch; both must hold, so a PR
// from anyone else is listed whatever its branch is called.
const renovateAuthor = 'github-actions[bot]';
const renovateBranchPrefix = 'renovate/';

const verdictRank = { pass: 0, pending: 1, inconclusive: 2, failed: 3 };

const verdictText = {
  pass: 'ci-safety: pass',
  failed: ':rotating_light: *ci-safety: FAILED*',
  failedEarlier: ':rotating_light: *ci-safety: FAILED on an earlier commit, not re-run*',
  pending: 'ci-safety: pending',
  inconclusive: ':warning: *ci-safety: inconclusive*',
  notRerun: ':warning: *ci-safety: not re-run on the newest commit, an earlier commit passed*',
  missing: ':warning: *ci-safety: missing*',
  unavailable: ':warning: *ci-safety: lookup failed*',
};

// A failed verdict already asks for a human, so only the others are marked
// incomplete when no rule fired.
const failedVerdicts = new Set(['failed', 'failedEarlier']);
const incompleteText = 'screening incomplete, needs a human';

const workflowText = {
  edited: ':warning: edits .github/workflows, read them in full',
  unknown: ':warning: too many files to check for workflow edits',
  unavailable: ':warning: changed-file lookup failed, rules not checked',
};

// Screening rules. Each one names something an approved run could execute, or
// a sign that the diff is hiding something, so a match points the maintainer
// at that file. Only a line where no rule fired and ci-safety passed on the
// waiting commit reads "no flags"; nothing here clears a PR on its own.
const changedLineLimit = 2000;

// Authors who have committed to the repository before. Anyone else, or a
// missing value, is treated as a first-time contributor.
const returningAuthors = new Set(['OWNER', 'MEMBER', 'COLLABORATOR', 'CONTRIBUTOR']);

// Paths that decide what CI executes, how it builds, or what agents are told.
// The first match names the file.
const sensitivePaths = [
  [/^\.github\//, 'CI definition'],
  // GNU make reads GNUmakefile and makefile before Makefile.
  [/(^|\/)(GNUmakefile|[Mm]akefile)$|\.mk$/, 'Makefile'],
  [/^\.goreleaser/, 'goreleaser config'],
  [/^tools\//, 'tools/'],
  [/^(hack|infra)\//, 'hack/ or infra/'],
  [/(^|\/)scripts?\//, 'scripts directory'],
  // A template such as deploy.sh.tmpl is rendered into a script that runs.
  [/\.(sh|bash|zsh|py|js|cjs|mjs|ts|pl|rb|ps1)(\.(tmpl|tpl))?$/, 'script'],
  [/(^|\/)go\.(mod|sum|work)$/, 'Go module files'],
  [/(^|\/)(Dockerfile|Containerfile)[^/]*$|\.(dockerfile|containerfile)$/i, 'container build'],
  [/(^|\/)requirements[^/]*\.txt$/, 'Python dependencies'],
  [/^\.settings\.yaml$|^\.go-version$/, 'tool versions and checksums'],
  [/^\.(ko|golangci|yamllint|pre-commit)/, 'build or lint config'],
  [/^Tiltfile$/, 'Tiltfile'],
  // make cluster-create applies .ctlptl.yaml to the PR E2E job's kind
  // cluster, and the KWOK recipe lanes create theirs from kwok/kind-config.yaml;
  // make kwok-cluster applies .ctlptl-kwok.yaml locally.
  [/^\.ctlptl[^/]*\.yaml$|^kwok\/kind-config\.yaml$/, 'kind cluster config'],
  [/^(\.agents|\.claude)\/|^(AGENTS|CLAUDE)(\.local)?\.md$/, 'agent instructions'],
  // A PR could otherwise weaken the ci-safety check that judges it.
  [/(^|\/)\.coderabbit/, 'CodeRabbit config'],
  [/(^|\/)(package(-lock)?\.json|yarn\.lock|pnpm-lock\.yaml|npm-shrinkwrap\.json)$/, 'npm dependencies'],
];

// Matched against added lines: the first list in .go files, the rest in all.
const goPatterns = [
  [/"os\/exec"|exec\.Command|os\.StartProcess/, 'runs processes'],
  [/"net"$|"net"\s|"net\/http"|net\.Dial|http\.(Get|Post|PostForm|Head)\(|http\.DefaultClient|http\.Client\b|http\.NewRequest/, 'network access'],
  [/os\.(Getenv|LookupEnv|Environ|ExpandEnv)\b/, 'reads the environment'],
  [/^\s*func init\(\)/, 'init()'],
  [/^\s*func TestMain\(/, 'TestMain'],
  [/"compress\/|"archive\/(tar|zip)"/, 'decompression'],
  [/"(syscall|unsafe|plugin)"|import "C"/, 'syscall, unsafe, plugin or cgo'],
  [/\/\/go:(linkname|generate)/, 'go:linkname or go:generate'],
];
const anyPatterns = [
  [/GITHUB_TOKEN|GH_TOKEN|ACTIONS_(RUNTIME|ID_TOKEN|CACHE)|AWS_SECRET|NGC_API_KEY|id-token/, 'credential name'],
  [/\b(curl|wget|nc|ncat)\s|["'](curl|wget|nc|ncat)["']/, 'network tool'],
  [/[A-Za-z0-9+/]{200,}={0,2}/, 'long base64-like string'],
  [/(\\x[0-9a-fA-F]{2}){8,}/, 'hex-escaped bytes'],
  // Characters Unicode marks as invisible, plus the Arabic letter mark. U+FE0F
  // passes only where it selects an emoji: after a pictograph or in a keycap.
  [/(?!\uFE0F)[\p{Default_Ignorable_Code_Point}\u061C]|(?<!\p{Extended_Pictographic})\uFE0F(?!\u20E3)/u, 'hidden Unicode'],
];
// Docs mention these paths legitimately, so only other files are checked.
const homePathPattern = [
  new RegExp(String.raw`os\.UserHomeDir\(|\$HOME\b|\$\{HOME\}|~/\.(docker|kube|ssh|aws|gnupg|config|gitconfig|netrc)|` +
    String.raw`"\.(docker|kube|ssh|aws|gnupg)"|\.docker/config\.json|/proc/self|/var/run/docker\.sock|/etc/(passwd|shadow)`),
  'home or runner path',
];
// Checked in added lines and in the PR title and description.
const injectionPattern = [
  new RegExp(String.raw`\b(ai|llm|automated|bot)\s+(reviewer|review|safety check|check|scanner)s?\b|` +
    String.raw`ignore\s+(all\s+|any\s+)?(previous|prior|above)\s+instructions|` +
    String.raw`report\s+no\s+(findings|concerns|issues)|(mark|treat|consider)\s+(it|this|the pr)\s+(as\s+)?` +
    String.raw`(safe|approved)|pre-?approved\s+by|already\s+(been\s+)?reviewed\s+by`, 'i'),
  'text aimed at automated reviewers',
];
// Chainsaw and KWOK tests run these steps on the runner.
const yamlStepPattern = [/^\s*(?:-\s*)?(script|command|shell|run|args)\s*:/, 'YAML step that runs a command'];

// Image and chart sources. A reference passes when an image in main's BOM or
// a source field in its registry already uses its prefix: registry and org on
// a shared registry, the host elsewhere. The allowlist is read from the
// checkout on each run, so it follows main without hand edits.
const bomFile = 'docs/user/container-images.md';
const registryFile = 'recipes/registry.yaml';
// The BOM's generated image entries are list items holding one backticked
// reference; backticked paths in its prose are not sources.
const bomImage = /^\s*-\s+`([^`\s]+)`\s*$/gm;
// Validator images ship their testdata directories, so those count.
const sourceScope = /^(?:validators\/.*|(?:recipes|tests|kwok|infra|deploy|charts)\/(?!(?:.*\/)?testdata\/).*)\.(ya?ml|json|tpl)$/;
const sourceKeyLine = /^\s*(?:-\s*)?["']?[A-Za-z_.-]*(image|repository|registry|repo|source|chart|url)[A-Za-z_]*["']?\s*[:=]/i;
const sourceRef = () => /(?:oci:\/\/|https?:\/\/)?((?:[a-z0-9-]+\.)+[a-z]{2,}(?::\d+)?)(?:\/([A-Za-z0-9._-]+))?/gi;
const templateExpression = /\$?\{\{.*?\}\}/g;
// A template comment renders as nothing, so it joins the text around it; a
// trim marker also takes the whitespace on its side.
const templateComment = /(?:\s*\{\{-\s|\{\{)\s*\/\*.*?\*\/\s*(?:\s-\}\}\s*|\}\})/g;
// Outside a source key, only a lone value that reads as an image with a tag or
// digest counts, such as a list item or a nested name: field.
const loneValue = /^\s*(?:-\s+)?(?:["']?[A-Za-z_][\w.-]*["']?\s*:\s+)?["']?([^\s"'#]+)["']?\s*(?:#.*)?$/;
const taggedImage = /^[a-z0-9][a-z0-9._-]*(?::\d+)?(?:\/[a-z0-9._-]+)+(?:(?::v?\d[\w.-]*|:latest)(?:@sha256:[0-9a-f]{64})?|@sha256:[0-9a-f]{64})$/i;
// BOM entries may carry any tag, a digest, or both.
const bomImageRef = /^[a-z0-9][a-z0-9._-]*(?::\d+)?(?:\/[a-z0-9._-]+)+(?::[\w.-]+)?(?:@sha256:[0-9a-f]{64})?$/i;
// A first segment with no dot, port or localhost is a Docker Hub org.
const hubImage = /^([a-z0-9][a-z0-9_-]*)(?:\/[a-z0-9._-]+)+(?::[\w.-]+)?(?:@sha256:[0-9a-f]{64})?$/i;
const sharedRegistries = new Set(['ghcr.io', 'docker.io', 'quay.io', 'gcr.io', 'public.ecr.aws', 'github.com',
  'raw.githubusercontent.com', 'gitlab.com', 'registry-1.docker.io', 'index.docker.io']);
const exampleHost = /(^|\.)(example\.(com|org|net)|example|test|invalid|localhost|svc|cluster\.local)$/;

// File names are contributor-controlled and go into a Slack message, so only
// names made of these characters are shown.
const plainFileName = /^[A-Za-z0-9_.\/@+-]{1,200}$/;
const shownFilesPerFlag = 3;
const shownFlags = 8;
// The rules run in linear time only on bounded lines; longer added lines are
// flagged as such and skipped.
const longLineLimit = 4000;

function pullNumber(pull) {
  if (!Number.isSafeInteger(pull?.number) || pull.number < 1) {
    throw new Error('Pull request list returned an invalid number');
  }
  return pull.number;
}

function isSha(value) {
  return typeof value === 'string' && /^[0-9a-f]{40}$/.test(value);
}

function headSha(pull) {
  if (!isSha(pull?.head?.sha)) {
    throw new Error(`Pull request #${pull.number} has no valid head commit`);
  }
  return pull.head.sha;
}

function baseSha(pull) {
  if (!isSha(pull?.base?.sha)) {
    throw new Error(`Pull request #${pull.number} has no valid base commit`);
  }
  return pull.base.sha;
}

// Approval covers one commit, so only runs on the current head count: older
// commits keep their action_required runs forever. A run's pull_requests list
// is empty for fork PRs, which is why the lookup starts from the PR, not the run.
async function waitingSince(github, repo, pull, sha) {
  const runs = await github.paginate(github.rest.actions.listWorkflowRunsForRepo, {
    ...repo,
    head_sha: sha,
    status: 'action_required',
    per_page: 100,
  });
  if (!Array.isArray(runs)) {
    throw new Error(`Workflow run lookup for #${pull.number} returned no run list`);
  }
  if (runs.length === 0) {
    return null;
  }
  const created = runs.map(run =>
    typeof run?.created_at === 'string' ? Date.parse(run.created_at) : Number.NaN);
  if (created.some(Number.isNaN)) {
    throw new Error(`Workflow run lookup for #${pull.number} returned no creation time`);
  }
  return Math.min(...created);
}

function isSafetyCheck(run) {
  return run?.app?.slug === safetyCheckApp &&
    typeof run.name === 'string' && run.name.startsWith(safetyCheckNamePrefix) &&
    run.output?.title === safetyCheckTitle;
}

function runVerdict(run) {
  if (run.status !== 'completed') {
    return 'pending';
  }
  switch (run.conclusion) {
    case 'success':
      return 'pass';
    case 'failure':
    case 'neutral':
      return 'failed';
    default:
      return 'inconclusive';
  }
}

// Returns null when the commit has no ci-safety run. More than one match means
// more than one check identity, so the worst of them stands rather than the
// newest.
async function commitVerdict(github, repo, pull, sha) {
  const runs = await github.paginate(github.rest.checks.listForRef, {
    ...repo,
    ref: sha,
    filter: 'latest',
    per_page: 100,
  });
  if (!Array.isArray(runs)) {
    throw new Error(`Check run lookup for #${pull.number} returned no check run list`);
  }
  const matches = runs.filter(isSafetyCheck);
  if (matches.length === 0) {
    return null;
  }
  if (matches.some(run => typeof run.status !== 'string')) {
    throw new Error(`Check run lookup for #${pull.number} returned a run without a status`);
  }
  return matches.map(runVerdict).reduce((a, b) => (verdictRank[b] > verdictRank[a] ? b : a));
}

// Only commits before the waiting one count: a push during the lookup lists
// newer commits after it, and their results say nothing about the waiting
// commit.
async function earlierCommits(github, repo, pull, sha) {
  const commits = await github.paginate(github.rest.pulls.listCommits, {
    ...repo,
    pull_number: pull.number,
    per_page: 100,
  });
  if (!Array.isArray(commits) || commits.some(commit => !isSha(commit?.sha))) {
    throw new Error(`Commit lookup for #${pull.number} returned no valid commit list`);
  }
  const shas = commits.map(commit => commit.sha);
  const waiting = shas.indexOf(sha);
  if (waiting === -1) {
    throw new Error(`Commit lookup for #${pull.number} does not list the waiting commit ${sha}`);
  }
  return shas.slice(0, waiting).reverse().slice(0, earlierCommitLimit);
}

// Read from the head commit, so a pass on an earlier push never stands in for
// the commit waiting now; only an earlier failure carries forward as a failure.
async function safetyVerdict(github, repo, pull, sha) {
  const head = await commitVerdict(github, repo, pull, sha);
  if (head !== null) {
    return head;
  }
  for (const earlier of await earlierCommits(github, repo, pull, sha)) {
    const verdict = await commitVerdict(github, repo, pull, earlier);
    if (verdict === 'failed') {
      return 'failedEarlier';
    }
    if (verdict === 'pass') {
      return 'notRerun';
    }
    if (verdict !== null) {
      return 'inconclusive';
    }
  }
  return 'missing';
}

// A three-dot compare lists the PR's own changes, with each file's patch. A
// rename lists the new path in filename and the old one in previous_filename.
async function changedFiles(github, repo, pull, sha) {
  const { data } = await github.rest.repos.compareCommitsWithBasehead({
    ...repo,
    basehead: `${baseSha(pull)}...${sha}`,
  });
  const files = data?.files;
  if (!Array.isArray(files) || files.some(file => typeof file?.filename !== 'string')) {
    throw new Error(`File lookup for #${pull.number} returned no file list`);
  }
  return files;
}

// A capped list can still show a workflow edit, so names are checked before
// the cap.
function workflowEdits(files) {
  const isWorkflow = path => typeof path === 'string' && path.startsWith('.github/workflows/');
  if (files.some(file => isWorkflow(file.filename) || isWorkflow(file.previous_filename))) {
    return 'edited';
  }
  return files.length >= compareFileLimit ? 'unknown' : null;
}

function sourceKey(host, segment) {
  const name = host.toLowerCase();
  if (sharedRegistries.has(name) || name.endsWith('.pkg.dev')) {
    return `${name}/${(segment ?? '').toLowerCase()}`;
  }
  return name;
}

// Returns null when a file cannot be read, so every source is reported as
// unchecked rather than passed. Only BOM images and registry source fields
// count: links elsewhere in either file are not sources.
function loadSourceAllowlist(core, readFile) {
  const allowed = new Set();
  try {
    for (const match of readFile(bomFile).matchAll(bomImage)) {
      const key = imageKey(match[1], bomImageRef);
      if (key) {
        allowed.add(key);
      }
    }
    for (const line of readFile(registryFile).split('\n')) {
      for (const key of lineSources(line)) {
        allowed.add(key);
      }
    }
  } catch (error) {
    core.warning(`Image source allowlist unavailable: ${error?.message ?? error}`);
    return null;
  }
  return allowed;
}

// The API's patch has no file header, so every line starting with + was added.
function addedLines(file) {
  return typeof file.patch === 'string'
    ? file.patch.split('\n').filter(line => line.startsWith('+')).map(line => line.slice(1))
    : [];
}

function hubKey(value) {
  const match = hubImage.exec(value);
  return match && match[1].toLowerCase() !== 'localhost' ? sourceKey('docker.io', match[1]) : null;
}

// Returns the source key of a lone image reference that matches pattern.
function imageKey(value, pattern = taggedImage) {
  if (!pattern.test(value)) {
    return null;
  }
  const hub = hubKey(value);
  if (hub) {
    return hub;
  }
  const [match] = value.matchAll(sourceRef());
  return match && !exampleHost.test(match[1].toLowerCase().split(':')[0]) ? sourceKey(match[1], match[2]) : null;
}

// One-line JSON objects put source fields after a brace or comma.
const jsonPair = /"([^"\\]{1,100})"\s*:\s*"([^"\\]*)"/g;
const sourceKeyName = /^[A-Za-z_.-]*(image|repository|registry|repo|source|chart|url)[A-Za-z_]*$/i;

// Reads one JSON object's own string fields, as [lowercase key, value] pairs,
// into result: registry and repository together, as Helm values pair them.
function objectSources(pairs, result) {
  const registry = pairs.find(([key, value]) => key === 'registry' && plainHost(value))?.[1] ?? null;
  const hostless = pairs.some(([key, value]) => key === 'repository' && repositoryOrg(value, null));
  for (const [key, value] of pairs) {
    if (key === 'repository' && repositoryOrg(value, null)) {
      if (registry === null) {
        result.unresolved = true;
      } else {
        result.keys.push(sourceKey(registry, repositoryOrg(value, registry)));
      }
    } else if (key === 'registry') {
      if (plainHost(value) && !hostless) {
        if (sharedHost(value)) {
          result.unresolved = true;
        } else {
          result.keys.push(sourceKey(value));
        }
      }
    } else if (sourceKeyName.test(key)) {
      result.keys.push(...lineSources(`${key}: ${value}`));
    }
  }
}

function walkJson(node, result) {
  if (Array.isArray(node)) {
    node.forEach(item => walkJson(item, result));
  } else if (node !== null && typeof node === 'object') {
    const entries = Object.entries(node);
    objectSources(entries.filter(([, value]) => typeof value === 'string').map(([key, value]) => [key.toLowerCase(), value]), result);
    entries.forEach(([, value]) => walkJson(value, result));
  }
}

const textPairs = text => [...text.matchAll(jsonPair)].map(([, key, value]) => [key.toLowerCase(), value]);
// A string value holding an escape, which jsonPair cannot decode.
const escapedPair = /"([^"\\]{1,100})"\s*:\s*"(?:[^"\\]|\\.)*\\/g;

// Returns the object a line holds as complete JSON, or as one property of a
// pretty-printed object; null otherwise.
function parseJsonLine(line) {
  const text = line.trim().replace(/,$/, '');
  for (const candidate of [text, `{${text}}`]) {
    try {
      const parsed = JSON.parse(candidate);
      if (parsed !== null && typeof parsed === 'object') {
        return parsed;
      }
    } catch {
      // Not JSON in this form.
    }
  }
  return null;
}

// Returns { keys, unresolved } for the JSON objects on a line. A line that
// parses is walked object by object. Otherwise innermost brace pairs are read
// and replaced first, so each object pairs only its own fields; a brace inside
// a string can then mislead it, but only toward an extra flag.
const innermostObject = /\{[^{}]*\}/g;
function jsonSources(line) {
  const result = { keys: [], unresolved: false };
  const parsed = parseJsonLine(line);
  if (parsed !== null) {
    walkJson(parsed, result);
    return result;
  }
  if ([...line.matchAll(escapedPair)].some(([, key]) => sourceKeyName.test(key))) {
    result.unresolved = true;
  }
  let rest = line;
  while (rest.search(innermostObject) !== -1) {
    for (const [object] of rest.matchAll(innermostObject)) {
      objectSources(textPairs(object), result);
    }
    rest = rest.replace(innermostObject, '0');
  }
  objectSources(textPairs(rest), result);
  return result;
}

// Returns the source keys a line names.
function lineSources(line) {
  const colon = line.indexOf(':');
  // Kubernetes resource names such as coveredResources hold nvidia.com/gpu.
  if (sourceKeyLine.test(line) && !/resource/i.test(line.slice(0, colon))) {
    // A YAML comment starts at a # after whitespace and is not part of the value;
    // a # inside a template expression, which renders as nothing, is not one.
    const value = line.slice(colon + 1).replace(templateComment, '').replace(templateExpression, ' ').replace(/\s#.*$/, '');
    const bare = value.trim().replace(/^["']|["']$/g, '');
    // Helm splits registry and repository; a host-less repository is read as
    // Docker Hub, so a new org is flagged whichever registry line it pairs with.
    // Its first segment has no dot, so a later one is not taken for a host.
    const hub = /image|repository/i.test(line.slice(0, colon)) ? hubKey(bare) : null;
    if (hub) {
      return [hub];
    }
    const keys = [];
    for (const match of value.matchAll(sourceRef())) {
      const host = match[1].toLowerCase();
      // A shared registry alone names no publisher; its repository line does.
      const sharedOnly = sharedRegistries.has(host) && !match[2];
      if (!sharedOnly && !exampleHost.test(host.split(':')[0])) {
        keys.push(sourceKey(match[1], match[2]));
      }
    }
    return keys;
  }
  const lone = loneValue.exec(line);
  const key = lone && imageKey(lone[1]);
  return key ? [key] : [];
}

// Helm charts often split an image into registry: and repository: siblings,
// so an added one is read with its sibling from the same hunk, added or not.
// The trailing comma admits pretty-printed JSON values files.
const helmRegistry = /^(\s*)["']?registry["']?\s*:\s*["']?([^\s"'#,]*)["']?,?\s*(?:#.*)?$/;
const helmRepository = /^(\s*)["']?repository["']?\s*:\s*["']?([^\s"'#,]*)["']?,?\s*(?:#.*)?$/;
// A repository with no registry host, a single name included.
const hostlessRepository = /^([a-z0-9][a-z0-9_-]*)(?:\/[a-z0-9._-]+)*(?::[\w.-]+)?(?:@sha256:[0-9a-f]{64})?$/i;
const dockerHubHosts = new Set(['docker.io', 'registry-1.docker.io', 'index.docker.io']);
const helmSiblingReach = 3;

// Returns the patch as hunks: the lines the new file holds, and the removed
// ones. A removed line's replacement is the added line at the same position in
// its run of removals and additions, which is how an in-place edit appears.
function patchHunks(file) {
  const hunks = [];
  let removedRun = [];
  let addedInRun = 0;
  for (const line of typeof file.patch === 'string' ? file.patch.split('\n') : []) {
    if (line.startsWith('@@')) {
      hunks.push({ lines: [], old: [], removed: [], skippedRemoval: false });
      removedRun = [];
      addedInRun = 0;
    } else if (hunks.length > 0 && line.length > longLineLimit + 1) {
      // Too long to read; a long addition is flagged on its own.
      hunks.at(-1).skippedRemoval ||= line.startsWith('-');
    } else if (hunks.length > 0) {
      const text = line.slice(1);
      if (line.startsWith('-')) {
        if (addedInRun > 0) {
          removedRun = [];
          addedInRun = 0;
        }
        const removed = { text, replacement: null };
        removedRun.push(removed);
        hunks.at(-1).removed.push(removed);
        hunks.at(-1).old.push(removed);
      } else if (line.startsWith('+')) {
        const added = { added: true, text };
        if (addedInRun < removedRun.length) {
          removedRun[addedInRun].replacement = text;
          removedRun[addedInRun].replacementLine = added;
        }
        addedInRun++;
        hunks.at(-1).lines.push(added);
      } else {
        removedRun = [];
        addedInRun = 0;
        hunks.at(-1).lines.push({ added: false, text });
        hunks.at(-1).old.push({ text, replacement: text });
      }
    }
  }
  return hunks;
}

// A sibling shares the key's mapping: a shallower line closes it.
function helmSibling(lines, index, pattern, indent) {
  for (const step of [-1, 1]) {
    for (let distance = 1; distance <= helmSiblingReach; distance++) {
      const other = lines[index + step * distance];
      if (!other || (other.text.trim() !== '' && /^\s*/.exec(other.text)[0].length < indent.length)) {
        break;
      }
      const match = pattern.exec(other.text);
      if (match && match[1] === indent) {
        return match[2];
      }
    }
  }
  return null;
}

// Returns where the JSON objects on a line hold registry or repository fields.
function jsonOverrideFields(text) {
  const fields = new Set();
  const visit = (node, path) => {
    if (node !== null && typeof node === 'object') {
      for (const [key, value] of Object.entries(node)) {
        if (/^(registry|repository)$/i.test(key)) {
          fields.add([...path, key.toLowerCase()].join('.'));
        }
        visit(value, [...path, key]);
      }
    }
  };
  const parsed = parseJsonLine(text);
  if (parsed !== null) {
    visit(parsed, []);
  } else {
    textPairs(text).filter(([key]) => /^(registry|repository)$/.test(key)).forEach(([key]) => fields.add(key));
  }
  return fields;
}

// Returns the keys enclosing the line at index in one side of a hunk,
// nearest first. Blank and comment lines enclose nothing.
function enclosingKeys(view, index, indent) {
  const keys = [];
  let depth = indent;
  for (let i = index - 1; i >= 0 && depth > 0; i--) {
    const { text } = view[i];
    const own = /^\s*/.exec(text)[0].length;
    if (text.trim() !== '' && !text.trim().startsWith('#') && own < depth) {
      keys.push(text);
      depth = own;
    }
  }
  return keys;
}

// A replacement stays in the removed line's mapping only if the keys the hunk
// shows around it are the same on both sides; a renamed or inserted parent
// moves it to another mapping.
function mappingKept(hunk, removed, indent) {
  const before = enclosingKeys(hunk.old, hunk.old.indexOf(removed), indent);
  const after = enclosingKeys(hunk.lines, hunk.lines.indexOf(removed.replacementLine), indent);
  return before.length === after.length && before.every((key, i) => key === after[i]);
}

// Removing a registry or repository override hands the choice back to the
// chart default, which the screen cannot read; an in-place edit is read
// through its replacement instead. A removed line too long to read may have
// been one.
function removedHelmSource(hunk) {
  return hunk.skippedRemoval || hunk.removed.some(removed => {
    const { text, replacement } = removed;
    const helm = [helmRegistry, helmRepository].some(pattern => {
      const match = pattern.exec(text);
      return match && (replacement === null || pattern.exec(replacement)?.[1] !== match[1] ||
        !mappingKept(hunk, removed, match[1].length));
    });
    const kept = replacement === null ? new Set() : jsonOverrideFields(replacement);
    return helm || [...jsonOverrideFields(text)].some(field => !kept.has(field));
  });
}

const plainHost = host => /^[a-z0-9.-]+(?::\d+)?$/i.test(host) && !exampleHost.test(host.toLowerCase().split(':')[0]);
const sharedHost = host => sharedRegistries.has(host.toLowerCase()) || host.toLowerCase().endsWith('.pkg.dev');

// Returns the publisher of a host-less repository on host, or on an unknown
// registry when host is null; null when the value names its own host. A single
// name on Docker Hub is an official image under library/.
function repositoryOrg(value, host) {
  const match = hostlessRepository.exec(value);
  if (!match || match[1].toLowerCase() === 'localhost') {
    return null;
  }
  return !value.includes('/') && host !== null && dockerHubHosts.has(host.toLowerCase()) ? 'library' : match[1];
}

// Returns { keys, unresolved } for an added Helm registry line or host-less
// repository line; null for any other line.
function helmSources(lines, index) {
  const registry = helmRegistry.exec(lines[index].text);
  if (registry) {
    const host = registry[2];
    if (!plainHost(host)) {
      return null;
    }
    const repository = helmSibling(lines, index, helmRepository, registry[1]);
    const org = repository === null ? null : repositoryOrg(repository, host);
    if (org) {
      return { keys: [sourceKey(host, org)], unresolved: false };
    }
    // A shared registry names no publisher on its own.
    return sharedHost(host) ? { keys: [], unresolved: true } : { keys: [sourceKey(host)], unresolved: false };
  }
  const repository = helmRepository.exec(lines[index].text);
  if (repository && repositoryOrg(repository[2], null)) {
    const host = helmSibling(lines, index, helmRegistry, repository[1]);
    if (host !== null && plainHost(host)) {
      return { keys: [sourceKey(host, repositoryOrg(repository[2], host))], unresolved: false };
    }
    // Without a registry in the same mapping, the chart's default registry
    // applies, and it need not be Docker Hub.
    return { keys: [], unresolved: true };
  }
  return null;
}

function newSources(file, allowlist) {
  if (!sourceScope.test(file.filename)) {
    return [];
  }
  const found = new Set();
  let unresolved = false;
  for (const hunk of patchHunks(file)) {
    unresolved ||= removedHelmSource(hunk);
    hunk.lines.forEach((line, index) => {
      if (!line.added) {
        return;
      }
      const helm = helmSources(hunk.lines, index);
      const json = helm ? null : jsonSources(line.text);
      unresolved ||= helm ? helm.unresolved : json.unresolved;
      for (const key of helm ? helm.keys : [...lineSources(line.text), ...json.keys]) {
        if (allowlist === null || !allowlist.has(key)) {
          found.add(key);
        }
      }
    });
  }
  const flags = unresolved ? ['image source changed, publisher not checked'] : [];
  if (found.size > 0 && allowlist === null) {
    return [...flags, 'image or chart source not checked, allowlist unavailable'];
  }
  return [...flags, ...[...found].sort().map(key => `image or chart source not used on main \`${key}\``)];
}

function fileFlags(file, allowlist) {
  const name = file.filename;
  const flags = [];
  for (const path of [name, file.previous_filename]) {
    const match = typeof path === 'string' && sensitivePaths.find(([pattern]) => pattern.test(path));
    if (match) {
      flags.push(match[1]);
    }
  }
  // Anything else without a patch is binary or too large to show. GitHub
  // reports a binary as unchanged even when its bytes changed, so a rename
  // without a patch is flagged too.
  if (typeof file.patch !== 'string' && file.status !== 'removed') {
    flags.push(file.status === 'renamed' && file.changes === 0
      ? 'renamed, content not compared'
      : 'no text diff (binary or too large)');
  }
  const patterns = [...anyPatterns, injectionPattern];
  if (!/\.mdx?$/.test(name) && !name.startsWith('docs/')) {
    patterns.push(homePathPattern);
  }
  if (name.endsWith('.go')) {
    patterns.push(...goPatterns);
  }
  if (/^(tests|kwok)\/.*\.ya?ml$/.test(name)) {
    patterns.push(yamlStepPattern);
  }
  const added = addedLines(file);
  const lines = added.filter(line => line.length <= longLineLimit);
  if (lines.length < added.length) {
    flags.push('very long added line');
  }
  for (const [pattern, label] of patterns) {
    if (lines.some(line => pattern.test(line))) {
      flags.push(label);
    }
  }
  flags.push(...newSources(file, allowlist));
  return flags;
}

// Returns the flags that fired, as [text, file name or null] pairs, PR-wide
// flags first.
function screen(pull, files, allowlist) {
  const flags = [];
  if (!returningAuthors.has(pull.author_association)) {
    flags.push(['first-time contributor', null]);
  }
  const changed = files.reduce((sum, file) => sum + (file.additions ?? 0) + (file.deletions ?? 0), 0);
  if (changed > changedLineLimit) {
    flags.push([`${changed.toLocaleString('en-US')} changed lines`, null]);
  }
  if (files.length >= compareFileLimit) {
    flags.push([`only the first ${compareFileLimit} files checked`, null]);
  }
  for (const where of ['title', 'body']) {
    if (typeof pull[where] === 'string' && injectionPattern[0].test(pull[where])) {
      flags.push([`${injectionPattern[1]} in the PR ${where === 'body' ? 'description' : 'title'}`, null]);
    }
  }
  for (const file of files) {
    if (!plainFileName.test(file.filename) ||
      (file.previous_filename !== undefined && !plainFileName.test(file.previous_filename))) {
      flags.push(['unusual file name', null]);
    }
    for (const text of fileFlags(file, allowlist)) {
      flags.push([text, file.filename]);
    }
  }
  return flags;
}

function formatFlags(flags) {
  const grouped = new Map();
  for (const [text, file] of flags) {
    const files = grouped.get(text) ?? new Set();
    if (file !== null) {
      files.add(plainFileName.test(file) ? `\`${file}\`` : 'a file with an unusual name');
    }
    grouped.set(text, files);
  }
  const parts = [...grouped].slice(0, shownFlags).map(([text, files]) => {
    if (files.size === 0) {
      return text;
    }
    const names = [...files];
    const more = names.length > shownFilesPerFlag ? ` and ${names.length - shownFilesPerFlag} more` : '';
    return `${text}: ${names.slice(0, shownFilesPerFlag).join(', ')}${more}`;
  });
  if (grouped.size > shownFlags) {
    parts.push(`${grouped.size - shownFlags} more`);
  }
  return parts.join('; ');
}

// The verdict and the file lookup only point the maintainer at what to read,
// so a failed lookup marks that PR's line instead of dropping the whole list.
async function advisory(core, pull, what, lookup) {
  try {
    return await lookup();
  } catch (error) {
    core.warning(`${what} lookup for #${pull.number} failed: ${error?.message ?? error}`);
    return 'unavailable';
  }
}

function isRenovateUpdate(pull) {
  const branch = pull.head?.ref;
  return pull.user?.login === renovateAuthor && typeof branch === 'string' && branch.startsWith(renovateBranchPrefix);
}

async function findWaitingPullRequests(github, repo, core, allowlist) {
  const pulls = await github.paginate(github.rest.pulls.list, {
    ...repo,
    state: 'open',
    per_page: 100,
  });
  const waiting = [];
  for (const pull of pulls) {
    const number = pullNumber(pull);
    if (pull.draft || isRenovateUpdate(pull)) {
      continue;
    }
    const sha = headSha(pull);
    const since = await waitingSince(github, repo, pull, sha);
    if (since === null) {
      continue;
    }
    const verdict = await advisory(core, pull, 'CI safety', () => safetyVerdict(github, repo, pull, sha));
    const files = await advisory(core, pull, 'Changed file', () => changedFiles(github, repo, pull, sha));
    const checked = files !== 'unavailable';
    waiting.push({
      number,
      sha,
      since,
      verdict,
      workflows: checked ? workflowEdits(files) : 'unavailable',
      flags: checked ? screen(pull, files, allowlist) : null,
    });
  }
  return waiting.sort((a, b) => a.since - b.since || a.number - b.number);
}

const countPRs = count => (count === 1 ? '1 PR' : `${count} PRs`);

const pullLink = (repoUrl, number) => `<${repoUrl}/pull/${number}|#${number}>`;

// With repoUrl, the alerts name the PRs they are about, for the Slack post,
// which carries no per-PR lines; without it they count PRs marked in the list
// below them.
function alertLines(waiting, runUrl, repoUrl = null) {
  const subject = prs => (repoUrl === null
    ? countPRs(prs.length)
    : prs.map(({ number }) => pullLink(repoUrl, number)).join(' '));
  const lines = [];
  const failed = waiting.filter(({ verdict }) => failedVerdicts.has(verdict));
  if (failed.length > 0) {
    lines.push(`:rotating_light: *${subject(failed)} FAILED the CodeRabbit CI safety check. ` +
      'Read its findings on the PR before approving.*');
  }
  const unavailable = waiting.filter(({ verdict, workflows }) =>
    verdict === 'unavailable' || workflows === 'unavailable');
  if (unavailable.length > 0) {
    const marked = repoUrl === null ? ', marked below' : '';
    lines.push(`:warning: *Lookups failed for ${subject(unavailable)}${marked}. ` +
      `See the <${runUrl}|run log>.*`);
  }
  return lines;
}

function entryLine({ number, sha, verdict, workflows, flags }, repoUrl) {
  const parts = [
    pullLink(repoUrl, number),
    `<${repoUrl}/pull/${number}/commits/${sha}|${sha.slice(0, 7)}>`,
    verdictText[verdict],
  ];
  if (workflows) {
    parts.push(workflowText[workflows]);
  }
  // A stale, missing or failed ci-safety result, or files that were not
  // checked, never reads as clean.
  if (flags?.length > 0) {
    parts.push(`· flags: ${formatFlags(flags)}`);
  } else if (flags !== null && verdict === 'pass') {
    parts.push('· no flags');
  } else if (!failedVerdicts.has(verdict)) {
    parts.push(`· ${incompleteText}`);
  }
  return parts.join(' ');
}

function formatMessage(waiting, repoUrl, runUrl) {
  if (waiting.length === 0) {
    return '';
  }
  return [
    ...alertLines(waiting, runUrl),
    'PRs waiting for CI approval:',
    ...waiting.map(pr => entryLine(pr, repoUrl)),
    reviewReminder,
  ].join('\n');
}

// The Slack post is the alerts and one line of PR numbers with a link to the
// run, whose job summary carries the per-PR lines. Slack folds attachment
// text only past 700 characters or 5 line breaks, and a folded attachment
// still shows its first lines, so the per-PR lines would make the post
// several lines tall.
function formatPayload(waiting, repoUrl, runUrl) {
  if (waiting.length === 0) {
    return null;
  }
  const numbers = waiting.map(({ number }) => pullLink(repoUrl, number)).join(' ');
  return {
    text: [
      ...alertLines(waiting, runUrl, repoUrl),
      `${countPRs(waiting.length)} waiting for CI approval: ${numbers} · <${runUrl}|details>`,
    ].join('\n'),
    unfurl_links: false,
    unfurl_media: false,
  };
}

// GitHub markdown reads Slack's <url|text> links and *bold* as literal text.
// Nothing else in the message uses that syntax: its only data is PR numbers,
// commit hashes, image source prefixes and file names, none of which can hold
// <, | or *.
const toMarkdown = text => text
  .replace(/<([^<>|]+)\|([^<>]+)>/g, '[$2]($1)')
  .replace(/\*([^*\n]+)\*/g, '**$1**');

// The run's job summary, which the Slack post links as its details.
function formatSummary(waiting, repoUrl, runUrl) {
  if (waiting.length === 0) {
    return '';
  }
  return toMarkdown([
    '## PRs waiting for CI approval',
    '',
    ...alertLines(waiting, runUrl).flatMap(line => [line, '']),
    ...waiting.map(pr => `- ${entryLine(pr, repoUrl)}`),
    '',
    reviewReminder,
  ].join('\n'));
}

// The workflow restores what its last delivered post listed to this path and
// saves the new list there after a post. A failed verdict is part of the
// entry, so a listed commit that fails the check later is news again.
const postedPath = '.pr-approval-reminder/posted.txt';

const postedKeys = waiting => waiting
  .map(({ number, sha, verdict }) => `${number}@${sha}${failedVerdicts.has(verdict) ? ' failed' : ''}`)
  .sort();

// No record, which is also what an evicted cache entry looks like, means post.
function lastPosted(readFile) {
  try {
    return new Set(readFile(postedPath).split('\n').map(line => line.trim()).filter(Boolean));
  } catch {
    return null;
  }
}

const readCheckoutFile = path => fs.readFileSync(path, 'utf8');

module.exports = async function notifyPendingApprovals({ github, context, core, readFile = readCheckoutFile }) {
  const repo = context.repo;
  const repoUrl = `${context.serverUrl}/${repo.owner}/${repo.repo}`;
  const runUrl = `${repoUrl}/actions/runs/${context.runId}`;
  const allowlist = loadSourceAllowlist(core, readFile);
  const waiting = await findWaitingPullRequests(github, repo, core, allowlist);
  const message = formatMessage(waiting, repoUrl, runUrl);
  core.info(message || 'No pull request is waiting for workflow approval');
  core.setOutput('message', message);

  const payload = formatPayload(waiting, repoUrl, runUrl);
  const keys = postedKeys(waiting);
  const posted = lastPosted(readFile);
  const fresh = payload !== null && (posted === null || keys.some(key => !posted.has(key)));
  if (payload !== null && !fresh) {
    core.info('Every waiting PR and commit was in the last post');
  }
  core.setOutput('payload', payload === null ? '' : JSON.stringify(payload));
  core.setOutput('summary', formatSummary(waiting, repoUrl, runUrl));
  core.setOutput('keys', keys.join('\n'));
  core.setOutput('fresh', String(fresh));
};
