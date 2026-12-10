// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
// SPDX-License-Identifier: Apache-2.0

const assert = require('node:assert/strict');
const test = require('node:test');
const notifyPendingApprovals = require('./pr-approval-notify.cjs');

const repo = { owner: 'NVIDIA', repo: 'aicr' };
const context = { repo, serverUrl: 'https://github.com', runId: 4242 };
// Distinct numbers below 16^7 give distinct seven-character prefixes.
const sha = n => n.toString(16).padStart(7, '0').padEnd(40, '0');
const baseSha = sha(1);
const pull = (number, { draft = false, head = sha(number), base = baseSha } = {}) =>
  ({ number, draft, head: { sha: head }, base: { sha: base } });
const link = number => `<https://github.com/NVIDIA/aicr/pull/${number}|#${number}>`;
const entry = (number, head = sha(number)) =>
  `${link(number)} <https://github.com/NVIDIA/aicr/pull/${number}/commits/${head}|${head.slice(0, 7)}>`;
const runLog = '<https://github.com/NVIDIA/aicr/actions/runs/4242|run log>';
const reminder = 'Read the full diff before approving. Approved runs execute this code in AICR CI. ' +
  'A ci-safety pass means CodeRabbit found no CI-abuse signals, not that the PR is safe. ' +
  'Look hardest at .github/, Makefile, .goreleaser.yaml, tools/, scripts, go.mod/go.sum and tests.';
const FAILED = ':rotating_light: *ci-safety: FAILED*';
const FAILED_EARLIER = ':rotating_light: *ci-safety: FAILED on an earlier commit, not re-run*';
const NOT_RERUN = ':warning: *ci-safety: not re-run on the newest commit, an earlier commit passed*';
const INCONCLUSIVE = ':warning: *ci-safety: inconclusive*';
const MISSING = ':warning: *ci-safety: missing*';
const UNAVAILABLE = ':warning: *ci-safety: lookup failed*';
const WORKFLOWS_UNAVAILABLE = ':warning: workflow edit lookup failed';

const safetyRun = (status, conclusion, overrides = {}) => ({
  name: 'CodeRabbit / 9bf40eaf801c',
  app: { slug: 'coderabbitai' },
  output: { title: 'CI safety' },
  status,
  conclusion,
  ...overrides,
});
const passed = () => safetyRun('completed', 'success');
const failed = () => safetyRun('completed', 'failure');

// `checks` and `files` are keyed by commit SHA and `commits` by PR number. A
// commit without a `checks` entry has a passing ci-safety run, a PR without a
// `commits` entry has only its head commit, and one without a `files` entry
// changes only Go code. A `files` entry is a path or a compare file object.
function fixture({
  pulls, waiting = {}, checks = {}, files = {}, commits = {},
  runsResponse, checksResponse, commitsResponse, compareResponse,
}) {
  const runLookups = [];
  const checkLookups = [];
  const commitLookups = [];
  const compares = [];
  const outputs = {};
  const logs = [];
  const warnings = [];
  const github = {
    paginate: async (method, params) => {
      if (method === github.rest.pulls.list) {
        assert.deepEqual(params, { ...repo, state: 'open', per_page: 100 });
        return pulls;
      }
      if (method === github.rest.checks.listForRef) {
        checkLookups.push(params);
        if (checksResponse) {
          return checksResponse(params);
        }
        return checks[params.ref] ?? [passed()];
      }
      if (method === github.rest.pulls.listCommits) {
        commitLookups.push(params);
        if (commitsResponse) {
          return commitsResponse(params);
        }
        const shas = commits[params.pull_number] ?? [sha(params.pull_number)];
        return shas.map(s => ({ sha: s }));
      }
      assert.equal(method, github.rest.actions.listWorkflowRunsForRepo);
      runLookups.push(params);
      if (runsResponse) {
        return runsResponse(params);
      }
      return (waiting[params.head_sha] ?? []).map(created_at => ({ created_at }));
    },
    rest: {
      pulls: {
        list: () => {},
        listCommits: () => {
          throw new Error('Commit lookups must page through github.paginate');
        },
      },
      actions: {
        listWorkflowRunsForRepo: () => {
          throw new Error('Run lookups must page through github.paginate');
        },
      },
      checks: {
        listForRef: () => {
          throw new Error('Check run lookups must page through github.paginate');
        },
      },
      repos: {
        compareCommitsWithBasehead: async params => {
          compares.push(params);
          if (compareResponse) {
            return compareResponse(params);
          }
          const head = params.basehead.split('...')[1];
          const changed = files[head] ?? ['pkg/recipe/builder.go'];
          return { data: { files: changed.map(f => (typeof f === 'string' ? { filename: f } : f)) } };
        },
      },
    },
  };
  const core = {
    info: message => logs.push(message),
    warning: message => warnings.push(message),
    setOutput: (name, value) => { outputs[name] = value; },
  };
  return { github, core, runLookups, checkLookups, commitLookups, compares, outputs, logs, warnings };
}

async function run(f) {
  await notifyPendingApprovals({ github: f.github, context, core: f.core });
  return f.outputs.message;
}

async function lineFor(options, number = 3713) {
  const lines = (await run(fixture(options))).split('\n');
  return lines.find(line => line.startsWith(link(number)));
}

const oneWaiting = { pulls: [pull(3713)], waiting: { [sha(3713)]: ['2026-11-19T09:00:00Z'] } };

test('lists ready PRs whose head commit awaits approval, oldest wait first', async () => {
  const f = fixture({
    pulls: [pull(3713), pull(3906, { draft: true }), pull(3488), pull(3920), pull(3899), pull(3921)],
    // Newest first, as the API returns them.
    waiting: {
      [sha(3713)]: ['2026-11-19T09:00:00Z'],
      [sha(3906)]: ['2026-11-18T09:00:00Z'],
      [sha(3488)]: ['2026-10-29T09:00:00Z'],
      [sha(3920)]: ['2026-11-19T10:00:00Z', '2026-10-01T09:00:00Z'],
      [sha(3921)]: ['2026-11-19T09:00:00Z'],
    },
  });

  const message = await run(f);

  assert.equal(
    message,
    [
      'PRs waiting for CI approval:',
      `${entry(3920)} ci-safety: pass`,
      `${entry(3488)} ci-safety: pass`,
      `${entry(3713)} ci-safety: pass`,
      `${entry(3921)} ci-safety: pass`,
      reminder,
    ].join('\n'),
  );
  assert.deepEqual(f.logs, [message]);
  assert.deepEqual(
    f.runLookups.map(params => params.head_sha),
    [sha(3713), sha(3488), sha(3920), sha(3899), sha(3921)],
  );
  for (const params of f.runLookups) {
    assert.deepEqual(params, { ...repo, head_sha: params.head_sha, status: 'action_required', per_page: 100 });
  }
});

test('reads the verdict and changed files of the waiting head commit only', async () => {
  const f = fixture({
    pulls: [pull(3713, { base: sha(7) }), pull(3899)],
    waiting: { [sha(3713)]: ['2026-11-19T09:00:00Z'] },
  });

  await run(f);

  assert.deepEqual(f.checkLookups, [{ ...repo, ref: sha(3713), filter: 'latest', per_page: 100 }]);
  assert.deepEqual(f.commitLookups, []);
  assert.deepEqual(f.compares, [{ ...repo, basehead: `${sha(7)}...${sha(3713)}` }]);
});

test('takes the earliest waiting run from every page', async () => {
  const day = n => `2026-10-${String(n).padStart(2, '0')}T09:00:00Z`;
  const manyRuns = Array.from({ length: 150 }, (_, i) => (i === 149 ? '2026-09-01T09:00:00Z' : day(1 + (i % 28))));
  const f = fixture({
    pulls: [pull(3713), pull(3920)],
    // #3713 waits longer than any of #3920's first 100 runs but not its 150th.
    waiting: { [sha(3713)]: ['2026-09-15T09:00:00Z'], [sha(3920)]: manyRuns },
  });

  const lines = (await run(f)).split('\n');

  assert.deepEqual(lines.slice(1, 3), [`${entry(3920)} ci-safety: pass`, `${entry(3713)} ci-safety: pass`]);
});

test('reports the head commit\'s ci-safety verdict', async t => {
  const otherApp = { app: { slug: 'github-actions' } };
  const otherIdentity = { name: 'CodeRabbit / 3ec1432c9393' };
  const cases = [
    ['a pass', [passed()], 'ci-safety: pass'],
    ['a failure', [failed()], FAILED],
    ['a warning-mode failure', [safetyRun('completed', 'neutral')], FAILED],
    ['a queued run', [safetyRun('queued', null)], 'ci-safety: pending'],
    ['a run in progress', [safetyRun('in_progress', null)], 'ci-safety: pending'],
    ['an inconclusive run', [safetyRun('completed', 'action_required')], INCONCLUSIVE],
    ['a skipped run', [safetyRun('completed', 'skipped')], INCONCLUSIVE],
    ['a timed-out run', [safetyRun('completed', 'timed_out')], INCONCLUSIVE],
    ['a failure among another app\'s passes', [passed(), safetyRun('completed', 'success', otherApp), failed()], FAILED],
    ['a failure under another check identity, listed first', [safetyRun('completed', 'failure', otherIdentity), passed()], FAILED],
    ['a failure under another check identity, listed last', [passed(), safetyRun('completed', 'failure', otherIdentity)], FAILED],
    ['a pending run beside a pass', [passed(), safetyRun('in_progress', null, otherIdentity)], 'ci-safety: pending'],
    ['an inconclusive run beside a pending one', [safetyRun('queued', null), safetyRun('completed', 'cancelled', otherIdentity)], INCONCLUSIVE],
  ];
  for (const [name, runs, verdict] of cases) {
    await t.test(name, async () => {
      assert.equal(await lineFor({ ...oneWaiting, checks: { [sha(3713)]: runs } }), `${entry(3713)} ${verdict}`);
    });
  }
});

test('treats runs that are not the ci-safety check as no result', async t => {
  const cases = [
    ['no check run', []],
    ['another app\'s run with the same name and title', [safetyRun('completed', 'success', { app: { slug: 'github-actions' } })]],
    ['another CodeRabbit check', [safetyRun('completed', 'success', { output: { title: 'Title check' } })]],
    ['the CodeRabbit review status', [safetyRun('completed', 'success', { name: 'CodeRabbit', output: { title: 'Finished' } })]],
    ['a CodeRabbit run titled CI safety outside the check namespace', [safetyRun('completed', 'success', { name: 'CodeRabbit' })]],
    ['a CodeRabbit run without an output', [safetyRun('completed', 'success', { output: undefined })]],
  ];
  for (const [name, runs] of cases) {
    await t.test(name, async () => {
      assert.equal(await lineFor({ ...oneWaiting, checks: { [sha(3713)]: runs } }), `${entry(3713)} ${MISSING}`);
    });
  }
});

test('falls back to the newest earlier commit with a result when the head has none', async t => {
  // Oldest first, as the API returns them; sha(3713) is the head.
  const history = [sha(10), sha(11), sha(12), sha(3713)];
  const cases = [
    ['an earlier failure', { [sha(12)]: [failed()] }, FAILED_EARLIER],
    ['an earlier pass', { [sha(12)]: [passed()] }, NOT_RERUN],
    ['an earlier inconclusive run', { [sha(12)]: [safetyRun('completed', 'action_required')] }, INCONCLUSIVE],
    ['an earlier pending run', { [sha(12)]: [safetyRun('queued', null)] }, INCONCLUSIVE],
    ['a pass after an older failure', { [sha(12)]: [passed()], [sha(10)]: [failed()] }, NOT_RERUN],
    ['a failure behind commits without a result', { [sha(12)]: [], [sha(11)]: [], [sha(10)]: [failed()] }, FAILED_EARLIER],
    ['no result on any commit', { [sha(12)]: [], [sha(11)]: [], [sha(10)]: [] }, MISSING],
  ];
  for (const [name, earlier, verdict] of cases) {
    await t.test(name, async () => {
      const f = fixture({
        ...oneWaiting,
        commits: { 3713: history },
        checks: { [sha(3713)]: [], ...earlier },
      });

      const lines = (await run(f)).split('\n');

      assert.equal(lines.find(line => line.startsWith(link(3713))), `${entry(3713)} ${verdict}`);
      assert.deepEqual(f.commitLookups, [{ ...repo, pull_number: 3713, per_page: 100 }]);
    });
  }

  await t.test('a head that is the only commit', async () => {
    assert.equal(await lineFor({ ...oneWaiting, checks: { [sha(3713)]: [] } }), `${entry(3713)} ${MISSING}`);
  });
});

test('stops the earlier-commit walk after 20 commits', async () => {
  const history = [...Array.from({ length: 30 }, (_, i) => sha(100 + i)), sha(3713)];
  const checks = Object.fromEntries(history.map(s => [s, []]));
  // The 21st-newest earlier commit failed, one past the walk.
  checks[sha(109)] = [failed()];
  const f = fixture({ ...oneWaiting, commits: { 3713: history }, checks });

  const lines = (await run(f)).split('\n');

  assert.equal(lines.find(line => line.startsWith(link(3713))), `${entry(3713)} ${MISSING}`);
  assert.deepEqual(
    f.checkLookups.map(params => params.ref),
    [sha(3713), ...Array.from({ length: 20 }, (_, i) => sha(129 - i))],
  );
});

test('ignores commits pushed after the waiting one', async () => {
  // A push between the waiting-run lookup and the commit lookup lists sha(12)
  // after the waiting commit.
  const f = fixture({
    ...oneWaiting,
    commits: { 3713: [sha(10), sha(3713), sha(12)] },
    checks: { [sha(3713)]: [], [sha(12)]: [failed()], [sha(10)]: [passed()] },
  });

  const lines = (await run(f)).split('\n');

  assert.equal(lines.find(line => line.startsWith(link(3713))), `${entry(3713)} ${NOT_RERUN}`);
  assert.deepEqual(f.checkLookups.map(params => params.ref), [sha(3713), sha(10)]);
});

test('reports the lookup as failed when the commit list no longer has the waiting commit', async () => {
  const f = fixture({
    ...oneWaiting,
    commits: { 3713: [sha(10), sha(12)] },
    checks: { [sha(3713)]: [], [sha(12)]: [passed()] },
  });

  const lines = (await run(f)).split('\n');

  assert.equal(lines.find(line => line.startsWith(link(3713))), `${entry(3713)} ${UNAVAILABLE}`);
  assert.match(f.warnings[0], /does not list the waiting commit/);
  assert.deepEqual(f.checkLookups.map(params => params.ref), [sha(3713)]);
});

test('puts an alert above the list when any PR failed the check', async () => {
  const f = fixture({
    pulls: [pull(3713), pull(3488), pull(3920)],
    waiting: {
      [sha(3713)]: ['2026-11-19T09:00:00Z'],
      [sha(3488)]: ['2026-11-18T09:00:00Z'],
      [sha(3920)]: ['2026-11-17T09:00:00Z'],
    },
    commits: { 3920: [sha(20), sha(3920)] },
    checks: { [sha(3713)]: [failed()], [sha(3920)]: [], [sha(20)]: [failed()] },
  });

  const lines = (await run(f)).split('\n');

  assert.equal(
    lines[0],
    ':rotating_light: *2 PRs FAILED the CodeRabbit CI safety check. Read its findings on the PR before approving.*',
  );
  assert.equal(lines[1], 'PRs waiting for CI approval:');
});

test('names a single failed PR in the singular', async () => {
  const f = fixture({ ...oneWaiting, checks: { [sha(3713)]: [failed()] } });

  const lines = (await run(f)).split('\n');

  assert.ok(lines[0].startsWith(':rotating_light: *1 PR FAILED the CodeRabbit CI safety check.'));
});

test('adds no alert when no PR failed the check', async () => {
  const f = fixture({ ...oneWaiting, checks: { [sha(3713)]: [safetyRun('completed', 'action_required')] } });

  const lines = (await run(f)).split('\n');

  assert.equal(lines[0], 'PRs waiting for CI approval:');
});

test('flags edits to .github/workflows', async t => {
  const many = Array.from({ length: 300 }, (_, i) => `docs/page-${i}.md`);
  const cases = [
    ['a workflow edit', ['pkg/recipe/builder.go', '.github/workflows/merge-gate.yaml'], ' :warning: edits .github/workflows, read them in full'],
    [
      'a workflow renamed out of the directory',
      [{ filename: 'docs/merge-gate.yaml', previous_filename: '.github/workflows/merge-gate.yaml' }],
      ' :warning: edits .github/workflows, read them in full',
    ],
    ['a composite action edit', ['.github/actions/go-test/action.yml'], ''],
    ['a script edit', ['.github/scripts/pr-approval-notify.cjs', 'Makefile'], ''],
    ['a look-alike path', ['docs/.github/workflows/example.yaml'], ''],
    ['a rename between other paths', [{ filename: 'docs/b.md', previous_filename: 'docs/a.md' }], ''],
    ['no file changes', [], ''],
    ['as many files as the compare API lists', many, ' :warning: too many files to check for workflow edits'],
    [
      'a workflow edit in a capped list',
      [...many.slice(1), '.github/workflows/operator-e2e.yaml'],
      ' :warning: edits .github/workflows, read them in full',
    ],
    [
      'a workflow rename in a capped list',
      [...many.slice(1), { filename: 'docs/e2e.yaml', previous_filename: '.github/workflows/e2e.yaml' }],
      ' :warning: edits .github/workflows, read them in full',
    ],
  ];
  for (const [name, changed, flag] of cases) {
    await t.test(name, async () => {
      assert.equal(await lineFor({ ...oneWaiting, files: { [sha(3713)]: changed } }), `${entry(3713)} ci-safety: pass${flag}`);
    });
  }
});

test('shows a failed check and a workflow edit on the same line', async () => {
  const line = await lineFor({
    ...oneWaiting,
    checks: { [sha(3713)]: [failed()] },
    files: { [sha(3713)]: ['.github/workflows/merge-gate.yaml'] },
  });

  assert.equal(line, `${entry(3713)} ${FAILED} :warning: edits .github/workflows, read them in full`);
});

test('looks up nothing more for PRs that are not waiting', async () => {
  const f = fixture({
    pulls: [pull(3713), pull(3906, { draft: true })],
    waiting: { [sha(3906)]: ['2026-11-18T09:00:00Z'] },
  });

  assert.equal(await run(f), '');
  assert.deepEqual(f.logs, ['No pull request is waiting for workflow approval']);
  assert.deepEqual(f.checkLookups, []);
  assert.deepEqual(f.commitLookups, []);
  assert.deepEqual(f.compares, []);
});

test('fails the whole lookup when the list of waiting PRs cannot be trusted', async t => {
  const cases = [
    ['an invalid PR number', { pulls: [{ number: '3713', draft: false, head: { sha: sha(1) } }] }, /invalid number/],
    ['a missing head commit', { pulls: [pull(3713, { head: 'main' })] }, /no valid head commit/],
    ['a run lookup that is not a list', { pulls: [pull(3713)], runsResponse: () => ({}) }, /no run list/],
    [
      'a waiting run without a creation time',
      { pulls: [pull(3713)], waiting: { [sha(3713)]: ['2026-11-19T09:00:00Z', undefined] } },
      /no creation time/,
    ],
    [
      'a failed run lookup',
      { pulls: [pull(3713)], runsResponse: () => { throw new Error('API rate limit exceeded'); } },
      /rate limit/,
    ],
  ];
  for (const [name, options, error] of cases) {
    await t.test(name, async () => {
      const f = fixture(options);
      await assert.rejects(notifyPendingApprovals({ github: f.github, context, core: f.core }), error);
      assert.deepEqual(f.outputs, {});
    });
  }
});

test('marks a PR whose verdict or workflow lookup fails, with a warning above the list', async t => {
  const noHeadResult = { ...oneWaiting, checks: { [sha(3713)]: [] } };
  const cases = [
    ['a check run lookup that is not a list', { ...oneWaiting, checksResponse: () => ({}) }, UNAVAILABLE, '', /no check run list/],
    [
      'a ci-safety run without a status',
      { ...oneWaiting, checks: { [sha(3713)]: [safetyRun(undefined, null)] } },
      UNAVAILABLE, '', /without a status/,
    ],
    [
      'a failed check run lookup',
      { ...oneWaiting, checksResponse: () => { throw new Error('Resource not accessible by integration'); } },
      UNAVAILABLE, '', /not accessible/,
    ],
    [
      'a commit lookup that is not a list',
      { ...noHeadResult, commitsResponse: () => ({}) },
      UNAVAILABLE, '', /no valid commit list/,
    ],
    [
      'a commit without a valid SHA',
      { ...noHeadResult, commitsResponse: () => [{ sha: sha(10) }, { sha: 'main' }] },
      UNAVAILABLE, '', /no valid commit list/,
    ],
    [
      'a missing base commit',
      { pulls: [{ ...pull(3713), base: {} }], waiting: oneWaiting.waiting },
      'ci-safety: pass', ` ${WORKFLOWS_UNAVAILABLE}`, /no valid base commit/,
    ],
    [
      'an empty base commit',
      { pulls: [pull(3713, { base: '' })], waiting: oneWaiting.waiting },
      'ci-safety: pass', ` ${WORKFLOWS_UNAVAILABLE}`, /no valid base commit/,
    ],
    [
      'a base branch name instead of a commit',
      { pulls: [pull(3713, { base: 'main' })], waiting: oneWaiting.waiting },
      'ci-safety: pass', ` ${WORKFLOWS_UNAVAILABLE}`, /no valid base commit/,
    ],
    [
      'a file lookup without a file list',
      { ...oneWaiting, compareResponse: () => ({ data: {} }) },
      'ci-safety: pass', ` ${WORKFLOWS_UNAVAILABLE}`, /no file list/,
    ],
    [
      'a file entry without a name',
      { ...oneWaiting, compareResponse: () => ({ data: { files: [{ filename: 'go.mod' }, {}] } }) },
      'ci-safety: pass', ` ${WORKFLOWS_UNAVAILABLE}`, /no file list/,
    ],
  ];
  for (const [name, options, verdict, flag, error] of cases) {
    await t.test(name, async () => {
      const f = fixture(options);

      const lines = (await run(f)).split('\n');

      assert.deepEqual(lines.slice(0, 3), [
        `:warning: *Lookups failed for 1 PR, marked below. See the ${runLog}.*`,
        'PRs waiting for CI approval:',
        `${entry(3713)} ${verdict}${flag}`,
      ]);
      assert.equal(f.warnings.length, 1);
      assert.match(f.warnings[0], /#3713 failed: /);
      assert.match(f.warnings[0], error);
    });
  }
});

test('keeps listing other PRs when one PR\'s lookups fail', async () => {
  const f = fixture({
    pulls: [pull(3713), pull(3488), pull(3920)],
    waiting: {
      [sha(3713)]: ['2026-11-19T09:00:00Z'],
      [sha(3488)]: ['2026-11-18T09:00:00Z'],
      [sha(3920)]: ['2026-11-17T09:00:00Z'],
    },
    checksResponse: params => {
      if (params.ref === sha(3488)) {
        throw new Error('Server Error');
      }
      return params.ref === sha(3920) ? [failed()] : [passed()];
    },
    compareResponse: params => {
      if (params.basehead.endsWith(sha(3488))) {
        throw new Error('Server Error');
      }
      return { data: { files: [{ filename: 'go.mod' }] } };
    },
  });

  const lines = (await run(f)).split('\n');

  assert.deepEqual(lines, [
    ':rotating_light: *1 PR FAILED the CodeRabbit CI safety check. Read its findings on the PR before approving.*',
    `:warning: *Lookups failed for 1 PR, marked below. See the ${runLog}.*`,
    'PRs waiting for CI approval:',
    `${entry(3920)} ${FAILED}`,
    `${entry(3488)} ${UNAVAILABLE} ${WORKFLOWS_UNAVAILABLE}`,
    `${entry(3713)} ci-safety: pass`,
    reminder,
  ]);
  assert.deepEqual(f.warnings, [
    'CI safety lookup for #3488 failed: Server Error',
    'Workflow edit lookup for #3488 failed: Server Error',
  ]);
});

test('counts every PR with a failed lookup once', async () => {
  const f = fixture({
    pulls: [pull(3713), pull(3488)],
    waiting: { [sha(3713)]: ['2026-11-19T09:00:00Z'], [sha(3488)]: ['2026-11-18T09:00:00Z'] },
    checksResponse: () => { throw new Error('Server Error'); },
    compareResponse: () => { throw new Error('Server Error'); },
  });

  const lines = (await run(f)).split('\n');

  assert.equal(lines[0], `:warning: *Lookups failed for 2 PRs, marked below. See the ${runLog}.*`);
});
