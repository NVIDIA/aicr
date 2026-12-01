// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
// SPDX-License-Identifier: Apache-2.0

const assert = require('node:assert/strict');
const test = require('node:test');
const assignAuthor = require('./pr-auto-assign.cjs');

const repo = { owner: 'NVIDIA', repo: 'aicr' };
const users = (...logins) => logins.map(login => ({ login }));

function fixture({ payloadAssignees = [], liveAssignees = [], getError, addError, addedAssignees }) {
  const calls = { get: [], add: [] };
  const logs = { info: [], warning: [] };
  const github = {
    rest: {
      issues: {
        get: async params => {
          calls.get.push(params);
          if (getError) {
            throw getError;
          }
          return { data: { assignees: users(...liveAssignees) } };
        },
        addAssignees: async params => {
          calls.add.push(params);
          if (addError) {
            throw addError;
          }
          return { data: { assignees: users(...(addedAssignees ?? params.assignees)) } };
        },
      },
    },
  };
  const context = {
    repo,
    payload: { pull_request: { number: 42, user: { login: 'alice' }, assignees: users(...payloadAssignees) } },
  };
  const core = {
    info: message => logs.info.push(message),
    warning: message => logs.warning.push(message),
  };
  return { github, context, core, calls, logs };
}

test('assigns the author when the pull request has no assignee', async () => {
  const f = fixture({});
  await assignAuthor(f);
  assert.deepEqual(f.calls.get, [{ ...repo, issue_number: 42 }]);
  assert.deepEqual(f.calls.add, [{ ...repo, issue_number: 42, assignees: ['alice'] }]);
  assert.deepEqual(f.logs.warning, []);
  assert.deepEqual(f.logs.info, ['Assigned #42 to alice']);
});

test('keeps an assignee set after the event fired', async () => {
  const f = fixture({ payloadAssignees: [], liveAssignees: ['bob'] });
  await assignAuthor(f);
  assert.deepEqual(f.calls.add, []);
  assert.deepEqual(f.logs.info, ['#42 already assigned to bob']);
});

test('keeps an existing assignee', async () => {
  const f = fixture({ payloadAssignees: ['bob'], liveAssignees: ['bob', 'carol'] });
  await assignAuthor(f);
  assert.deepEqual(f.calls.add, []);
  assert.deepEqual(f.logs.info, ['#42 already assigned to bob, carol']);
});

test('warns when GitHub silently drops the author', async () => {
  const f = fixture({ addedAssignees: [] });
  await assignAuthor(f);
  assert.equal(f.calls.add.length, 1);
  assert.deepEqual(f.logs.warning, ['GitHub did not assign alice to #42']);
});

test('warns instead of failing when reading the pull request fails', async () => {
  const f = fixture({ getError: new Error('HTTP 502') });
  await assignAuthor(f);
  assert.deepEqual(f.calls.add, []);
  assert.deepEqual(f.logs.warning, ['Could not assign alice to #42: HTTP 502']);
});

test('warns instead of failing when the assignment fails', async () => {
  const f = fixture({ addError: new Error('Resource not accessible by integration') });
  await assignAuthor(f);
  assert.deepEqual(f.logs.warning, ['Could not assign alice to #42: Resource not accessible by integration']);
});
