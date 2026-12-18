// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const test = require('node:test');
const html = fs.readFileSync(path.join(__dirname, '../renderer/index.html'), 'utf8');
const script = new vm.Script(html.match(/^<script>\n([^]*?)<\/script>/m)[1]);

// Run the shipped script and its boot sequence against a local JSON fixture.
// The DOM stand-in records output; layout is checked manually in a browser.
class Element {
  children = [];
  attributes = {};
  dataset = {};
  classes = new Set();
  classList = {
    add: (...names) => names.forEach(name => this.classes.add(name)),
    remove: (...names) => names.forEach(name => this.classes.delete(name)),
    contains: name => this.classes.has(name),
    toggle: (name, force = !this.classes.has(name)) => {
      if (force) this.classes.add(name); else this.classes.delete(name);
      return force;
    },
  };
  _html = '';
  textContent = '';
  value = '';
  set innerHTML(value) { this._html = value; this.children = []; this.part = undefined; }
  get innerHTML() { return this._html; }
  appendChild(child) { this.children.push(child); return child; }
  append(...children) { this.children.push(...children); }
  setAttribute(name, value) { this.attributes[name] = value; }
  hasAttribute(name) { return Object.hasOwn(this.attributes, name); }
  addEventListener() {}
  removeEventListener() {}
  contains() { return false; }
  focus() {}
  querySelector() { return this.part ??= new Element(); }
  querySelectorAll(selector) {
    if (selector === 'tr.recipe-row') return this.children.filter(child => child.className === 'recipe-row');
    return [];
  }
}
async function renderer(index, series) {
  const elements = {};
  const requests = [];
  const context = vm.createContext({
    document: {
      body: new Element(),
      createElement: () => new Element(),
      getElementById: id => elements[id] ??= new Element(),
      querySelector: () => new Element(),
      querySelectorAll: () => [],
      addEventListener() {},
      removeEventListener() {},
    },
    window: {
      matchMedia: () => ({ matches: false, addEventListener() {} }),
      addEventListener() {},
      scrollTo() {},
    },
    location: { hash: '' },
    fetch: async url => {
      requests.push(url);
      if (series && url === `data/series/${series.recipe}.json`) return { ok: true, json: async () => series };
      assert.equal(url, 'data/index.json');
      return { ok: true, json: async () => index };
    },
    requestAnimationFrame: fn => fn(),
  });
  await script.runInContext(context);
  assert.deepEqual(requests, ['data/index.json']);
  assert.ok(!elements['landing-host'].innerHTML.includes('error-banner'));
  // Lexically declared state lives in the VM, not on the global object.
  const view = vm.runInContext('({esc, commitRow, criteria, TREE, DATA, COORD_TO_IDX, currentGroup, hashSegs, renderLandingCards, renderLandingRecipeGrid, renderTree, renderCatalog, renderLanding, renderMatrix, openTimeSeries, renderTip})', context);
  return { context: view, elements };
}
function fixture(service, displayName, populated = false) {
  const coord = { service, accelerator: 'h100', os: 'ubuntu', intent: 'training', platform: '' };
  return { sources: {}, criteria: { service: [service], accelerator: [], os: [], intent: [], platform: [] }, groups: [{
    service, ...(displayName === undefined ? {} : { displayName }),
    dashboards: populated ? [{ accelerator: 'h100', os: 'ubuntu', tabs: [{
      recipe: `h100-${service}-ubuntu-training`, coord, versions: [],
    }] }] : [],
  }] };
}
function markup(element) {
  return element.innerHTML + element.children.map(markup).join('') + (element.part ? markup(element.part) : '');
}

test('alternate deployment uses independent project and commit links', async () => {
  const links = {
    github: 'https://project.example.org/',
    docs: 'https://docs.example.org/start',
    install: 'curl -fsSL https://get.example.org | sh',
    commitBase: 'https://git.example.org/team/repo/-/commit/',
  };
  const { context, elements } = await renderer({ ...fixture('eks'), meta: { links } });
  const [install, docs, project] = elements['header-links'].children;
  assert.equal(install.children[1].textContent, links.install);
  assert.equal(docs.attributes.href, links.docs);
  assert.equal(project.attributes.href, links.github);
  assert.ok(context.commitRow('abc12345').includes('href="https://git.example.org/team/repo/-/commit/abc12345"'));
  assert.equal(context.commitRow('not-a-sha'), '');
});

test('commit links support legacy indexes and reject non-web targets', async () => {
  const links = { github: 'https://github.com/NVIDIA/aicr' };
  const { context } = await renderer({ ...fixture('eks'), meta: { links } });
  assert.ok(context.commitRow('abc1234').includes('href="https://github.com/NVIDIA/aicr/commit/abc1234"'));
  links.github = 'https://github.com/NVIDIA/aicr/';
  assert.ok(context.commitRow('abc1234').includes('href="https://github.com/NVIDIA/aicr/commit/abc1234"'));
  links.commitBase = 'javascript:alert(1)';
  assert.equal(context.commitRow('abc1234'), '');
  links.commitBase = 'https://git.example.org/a"b/';
  assert.ok(context.commitRow('abc1234').includes('href="https://git.example.org/a&quot;b/abc1234"'));
});

for (const [name, id, displayName] of [
  ['full name', 'eks', 'Amazon Elastic Kubernetes Service'],
  ['legacy JSON', 'metal3', undefined],
  ['empty name', 'nvke', ''],
  ['brand spelling', 'kind', 'kind'],
  ['k0s spelling', 'k0s', 'k0s'],
  ['wildcard', 'any', 'Any service'],
  ['empty ID', '', undefined],
  ['custom ID', 'Custom-Service-With-A-Very-Long-Exact-ID', undefined],
  ['custom name', 'custom', 'A very long custom service display name that must remain complete'],
  ['hostile ID', '<img src=x onerror="alert(1)">&\'custom', undefined],
  ['hostile name', 'custom', '<script>alert("x")</script>&\''],
]) {
  test(name, async () => {
    const { context: c, elements } = await renderer(fixture(id, displayName));
    const label = displayName || id;
    const full = label === id ? id : `${label} (${id})`;
    const host = new Element();
    c.renderLandingCards(host);
    const card = markup(host);
    assert.ok(card.includes(c.esc(label)), card);
    assert.ok(card.includes(c.esc(id)), card);
    assert.ok(card.indexOf(c.esc(label)) <= card.lastIndexOf(c.esc(id)));
    assert.ok(!card.includes('<script>') && !card.includes('<img'));
    assert.equal(elements['c-service'].children[1].value, id);
    assert.equal(elements['c-service'].children[1].textContent, full);
    assert.equal(c.TREE[0].name, id);
    c.renderTree();
    const tree = markup(elements['tree-host']);
    assert.ok(tree.includes(c.esc(label)) && tree.includes(c.esc(id)), tree);
    const toggle = elements['tree-host'].children[0].children[0].children[0];
    assert.equal(toggle.attributes['aria-label'], `collapse ${full} dashboards`);
    c.renderCatalog();
    assert.equal(elements['cat-group-name'].textContent, full);
    assert.ok(elements['catalog-crumb'].innerHTML.includes(c.esc(full)));
    assert.ok(markup(elements['catalog-host']).includes(c.esc(full)));
    assert.ok(!markup(elements['catalog-host']).includes('<script>'));
    c.criteria.service = 'non-matching-service';
    c.renderCatalog();
    const filtered = markup(elements['catalog-host']);
    assert.ok(filtered.includes('No <span class="mono">' + c.esc(full) + '</span> recipes match the current criteria selection.'), filtered);
    assert.ok(!filtered.includes('<script>') && !filtered.includes('<img'), filtered);
    assert.equal(c.hashSegs(id), '#/' + encodeURIComponent(id));
    const populated = await renderer(fixture(id, displayName, true));
    const rows = new Element();
    populated.context.renderLandingRecipeGrid(rows);
    const rowHTML = markup(rows);
    assert.ok(rowHTML.includes(c.esc(label)) && rowHTML.includes(c.esc(id)), rowHTML);
    assert.ok(!rowHTML.includes('<script>') && !rowHTML.includes('<img'));
    const rowLink = rows.children[0].children[0].part.children[0].children[0].children[0];
    assert.equal(rowLink.attributes['aria-label'], `open ${full} dashboard`);
  });
}

test('populated service rows retain labels, IDs and recipe routes', async () => {
  const id = 'mk8s', name = 'Nebius Managed Service for Kubernetes';
  const { context: c, elements } = await renderer(fixture(id, name, true));
  const host = new Element();
  c.renderLandingRecipeGrid(host);
  const row = markup(host);
  assert.ok(row.includes(name), row);
  assert.ok(row.indexOf(name) < row.indexOf('>mk8s<'), row);
  assert.equal(c.COORD_TO_IDX['mk8s/h100-ubuntu/training'], 0);
  assert.equal(c.DATA.recipes[0].coord.service, id);
  c.renderTree();
  const destination = elements['tree-host'].children[0].children[0].children[1];
  assert.equal(destination.href, '#/mk8s');
  assert.equal(destination.attributes['aria-label'], `open ${name} (${id}) dashboard`);
});

test('observations are visible in the grid and history without adding a passing source', async () => {
  const index = fixture('eks', undefined, true);
  index.sources = {
    a: { label: 'A', class: 'first-party', allowlisted: true },
    b: { label: 'B', class: 'community', allowlisted: true },
  };
  const tab = index.groups[0].dashboards[0].tabs[0];
  const row = { phase: 'conformance', name: 'probe' };
  tab.combined = { tests: [{ ...row, consensus: 'SINGLE', reported: 0,
    signers: [{ src: 'a', result: 'observed' }, { src: 'b', result: 'pass' }] }] };
  const series = { recipe: tab.recipe, rows: [row], builds: { a: [{ id: 'run', results: { probe: 'observed' } }] } };
  const { context: c, elements } = await renderer(index, series);
  const recipe = c.DATA.recipes[0];
  const probe = host => elements[host].children[0].children.at(-1).children
    .find(tr => tr.children[0].textContent === 'probe');

  c.renderMatrix(recipe);
  const [, consensus, observed, passed] = probe('matrix-host').children;
  assert.match(markup(consensus), />1 source</);
  assert.equal(observed.children[0].attributes['aria-label'], 'observed');
  assert.equal(passed.children[0].textContent, '✓');
  assert.notEqual(observed.children[0].textContent, '✓');
  assert.ok(c.renderTip(observed));
  assert.match(elements.tooltip.innerHTML, /class="tt-observed">observed</);

  await c.openTimeSeries(recipe, 'a');
  const [label, result] = probe('ts-host').children;
  assert.equal(label.textContent, 'probe');
  assert.equal(result.children[0].attributes['aria-label'], 'observed');
  assert.equal(result.children[0].textContent, observed.children[0].textContent);
  assert.ok(c.renderTip(result));
  assert.match(elements.tooltip.innerHTML, /class="tt-observed">observed</);
});

test('empty index renders without service assumptions', async () => {
  const { context: c } = await renderer({ sources: {}, criteria: {}, groups: [] });
  const host = new Element();
  c.renderLandingCards(host);
  c.renderTree();
  assert.ok(markup(host).includes('No recipes match'));
  assert.equal(c.currentGroup, null);
});

test('landing filter and catalog messages use the full service label at each site', async () => {
  const id = 'eks', name = 'Amazon Elastic Kubernetes Service';
  const full = name + ' (' + id + ')';
  const { context: c, elements } = await renderer(fixture(id, name, true));
  c.criteria.service = id;
  c.renderLanding();
  assert.equal(elements['landing-crit-note'].textContent,
    'Filtered: service ' + full + '. Groups and counts reflect matching recipes.');
  c.renderCatalog();
  assert.equal(elements['results-status'].textContent, '1 recipe shown for ' + full);
  c.criteria.service = 'other';
  c.renderCatalog();
  const empty = elements['catalog-host'].children.at(-1).innerHTML;
  assert.ok(empty.includes('<h3>No matching recipes for <span style="color:var(--green)">' + full + '</span></h3>'), empty);
  assert.ok(empty.includes('<p>No <span class="mono">' + full + '</span> recipes match the current criteria selection.'), empty);
  assert.ok(empty.includes('a signer attests an\n         <span class="mono">' + full + '</span> recipe'), empty);
});

test('catalog headings preserve service-name capitalization', () => {
  const rule = html.match(/#cat-group-name\s*\{([^}]+)\}/);
  assert.ok(rule, 'catalog heading rule is present');
  assert.match(rule[1], /(?:^|;)\s*text-transform\s*:\s*none\s*(?:;|$)/);
});
