// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
// SPDX-License-Identifier: Apache-2.0

const reviewReminder = 'Read the full diff before approving. Approved runs execute this code ' +
  'in AICR CI. A ci-safety pass means CodeRabbit found no CI-abuse signals, not that the PR is ' +
  'safe. Look hardest at .github/, Makefile, .goreleaser.yaml, tools/, scripts, go.mod/go.sum ' +
  'and tests.';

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

const workflowText = {
  edited: ':warning: edits .github/workflows, read them in full',
  unknown: ':warning: too many files to check for workflow edits',
  unavailable: ':warning: workflow edit lookup failed',
};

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

// A three-dot compare lists the PR's own changes. A rename lists the new path
// in filename and the old one in previous_filename. A capped list can still
// show a workflow edit, so names are checked before the cap.
async function workflowEdits(github, repo, pull, sha) {
  const { data } = await github.rest.repos.compareCommitsWithBasehead({
    ...repo,
    basehead: `${baseSha(pull)}...${sha}`,
  });
  const files = data?.files;
  if (!Array.isArray(files) || files.some(file => typeof file?.filename !== 'string')) {
    throw new Error(`File lookup for #${pull.number} returned no file list`);
  }
  const isWorkflow = path => typeof path === 'string' && path.startsWith('.github/workflows/');
  if (files.some(file => isWorkflow(file.filename) || isWorkflow(file.previous_filename))) {
    return 'edited';
  }
  return files.length >= compareFileLimit ? 'unknown' : null;
}

// The verdict and the workflow flag only point the maintainer at what to read,
// so a failed lookup marks that PR's line instead of dropping the whole list.
async function advisory(core, pull, what, lookup) {
  try {
    return await lookup();
  } catch (error) {
    core.warning(`${what} lookup for #${pull.number} failed: ${error?.message ?? error}`);
    return 'unavailable';
  }
}

async function findWaitingPullRequests(github, repo, core) {
  const pulls = await github.paginate(github.rest.pulls.list, {
    ...repo,
    state: 'open',
    per_page: 100,
  });
  const waiting = [];
  for (const pull of pulls) {
    const number = pullNumber(pull);
    if (pull.draft) {
      continue;
    }
    const sha = headSha(pull);
    const since = await waitingSince(github, repo, pull, sha);
    if (since === null) {
      continue;
    }
    waiting.push({
      number,
      sha,
      since,
      verdict: await advisory(core, pull, 'CI safety', () => safetyVerdict(github, repo, pull, sha)),
      workflows: await advisory(core, pull, 'Workflow edit', () => workflowEdits(github, repo, pull, sha)),
    });
  }
  return waiting.sort((a, b) => a.since - b.since || a.number - b.number);
}

const countPRs = count => (count === 1 ? '1 PR' : `${count} PRs`);

function formatMessage(waiting, repoUrl, runUrl) {
  if (waiting.length === 0) {
    return '';
  }
  const lines = [];
  const failed = waiting.filter(({ verdict }) => verdict === 'failed' || verdict === 'failedEarlier').length;
  if (failed > 0) {
    lines.push(`:rotating_light: *${countPRs(failed)} FAILED the CodeRabbit CI safety check. ` +
      'Read its findings on the PR before approving.*');
  }
  const unavailable = waiting.filter(({ verdict, workflows }) =>
    verdict === 'unavailable' || workflows === 'unavailable').length;
  if (unavailable > 0) {
    lines.push(`:warning: *Lookups failed for ${countPRs(unavailable)}, marked below. ` +
      `See the <${runUrl}|run log>.*`);
  }
  lines.push('PRs waiting for CI approval:');
  for (const { number, sha, verdict, workflows } of waiting) {
    const parts = [
      `<${repoUrl}/pull/${number}|#${number}>`,
      `<${repoUrl}/pull/${number}/commits/${sha}|${sha.slice(0, 7)}>`,
      verdictText[verdict],
    ];
    if (workflows) {
      parts.push(workflowText[workflows]);
    }
    lines.push(parts.join(' '));
  }
  lines.push(reviewReminder);
  return lines.join('\n');
}

module.exports = async function notifyPendingApprovals({ github, context, core }) {
  const repo = context.repo;
  const repoUrl = `${context.serverUrl}/${repo.owner}/${repo.repo}`;
  const waiting = await findWaitingPullRequests(github, repo, core);
  const message = formatMessage(waiting, repoUrl, `${repoUrl}/actions/runs/${context.runId}`);
  core.info(message || 'No pull request is waiting for workflow approval');
  core.setOutput('message', message);
};
