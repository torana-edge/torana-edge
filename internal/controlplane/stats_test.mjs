import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { runInNewContext } from 'node:vm';

const html = readFileSync(new URL('./dist/index.html', import.meta.url), 'utf8');
const inline = html.match(/<script>([\s\S]+?)<\/script>/)[1];
function dashboard() {
  const nodes = {};
  const context = {document: {
    addEventListener() {},
    getElementById(id) { return nodes[id] ??= {}; },
  }};
  runInNewContext(inline, context);
  return {context, nodes};
}

function render(data) {
  const {context, nodes} = dashboard();
  context.renderStats(data);
  return nodes;
}

test('traffic uses normalized prompt totals and cache share across providers', () => {
  const nodes = render({
    total_tokens_in: 372, total_tokens_out: 20, total_prompt_tokens: 500,
    total_cache_read_tokens: 320, total_cache_write_tokens: 0, prompt_cache_read_fraction: 0.64,
  });
  assert.equal(nodes.statTokens.textContent, '500 / 20');
  assert.equal(nodes.statCacheHitRatio.textContent, '64.0%');
});

test('cache share distinguishes missing input from a measured zero', () => {
  assert.equal(render({total_prompt_tokens: 0}).statCacheHitRatio.textContent, 'N/A');
  assert.equal(render({total_prompt_tokens: 10, prompt_cache_read_fraction: 0}).statCacheHitRatio.textContent, '0.0%');
});

test('plugin state shows shared usage and warns for either limit', () => {
  const {context, nodes} = dashboard();
  const state = {total_bytes: 80, max_total_bytes: 100, highest_key_count: 0, max_keys_per_plugin: 10};
  context.renderStats({plugin_state: state});
  assert.equal(nodes.statePressure.textContent, 'Near limit');
  assert.match(nodes.stateUsage.textContent, /80 of 100 shared bytes used.*No plugin keys/);
  context.renderStats({plugin_state: {...state, total_bytes: 20, highest_key_count: 10, plugin_with_most_keys: 'guard<test>'}});
  assert.equal(nodes.statePressure.textContent, 'At limit');
  assert.match(nodes.stateUsage.textContent, /guard<test> \(10 of 10\)/);
  assert.equal(nodes.stateUsage.innerHTML, undefined);
  context.renderStats({});
  assert.equal(nodes.stateUsage.textContent, 'Usage unavailable.');
  assert.equal(nodes.statePressure.textContent, '');
});

test('feed lists only transforming plugins in order and treats names as text', () => {
  const {context, nodes} = dashboard();
  context.addFeedEvent({
    verdict: 'transform', plugins: ['observer', 'first', 'second<name>'],
    transformed_by: ['first', 'second<name>'],
  });
  assert.match(nodes.feedTableBody.innerHTML, /transform.*first.*second&lt;name&gt;/);
  assert.doesNotMatch(nodes.feedTableBody.innerHTML, /observer|<name>/);
});
