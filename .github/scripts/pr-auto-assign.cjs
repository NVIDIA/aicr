// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Best effort: every outcome other than an assignment is a log line, never a
// thrown error, so the job cannot block a pull request.
module.exports = async function assignAuthor({ github, context, core }) {
  const pr = context.payload.pull_request;
  const author = pr.user.login;
  const target = { ...context.repo, issue_number: pr.number };

  try {
    // The event payload is a snapshot from when the event fired. API clients
    // such as `gh pr create --assignee` set assignees in a second call after
    // the PR exists, so only the live state shows them.
    const { data: live } = await github.rest.issues.get(target);
    const current = (live.assignees || []).map(a => a.login);
    if (current.length) {
      core.info(`#${pr.number} already assigned to ${current.join(', ')}`);
      return;
    }

    // GitHub drops a non-assignable user without erroring, so read the
    // result back instead of trusting the 2xx.
    const { data } = await github.rest.issues.addAssignees({ ...target, assignees: [author] });
    if ((data.assignees || []).some(a => a.login === author)) {
      core.info(`Assigned #${pr.number} to ${author}`);
    } else {
      core.warning(`GitHub did not assign ${author} to #${pr.number}`);
    }
  } catch (err) {
    core.warning(`Could not assign ${author} to #${pr.number}: ${err.message}`);
  }
};
