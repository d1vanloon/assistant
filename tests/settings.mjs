// Run with node tests/settings.mjs. No browser or credentials required.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { runInNewContext } from 'node:vm';

const field = { value: '', addEventListener() {}, classList: { toggle() {} } };
const server = {
  querySelector(selector) {
    if (selector === '.mcp-enabled') return { checked: true };
    const name = selector.match(/mcp-(\w+)-/)[1];
    return { value: { name: ' home ', url: ' http://home/mcp ', token: '********', allow: 'lamp, , door' }[name] };
  },
};
const servers = [server];
const fields = {
  '#mcp-list': { querySelectorAll: selector => selector === '.tool-entry' ? servers : [] },
  '#idle_seconds': { value: '30' },
  '#continuation_seconds': { value: '75' },
  '#wake-phrases': { value: ' hey jarvis\n\n okay computer ' },
  '#instructions': { value: 'Keep spacing.\n' },
};
const page = {
  window: { location: {}, addEventListener() {} },
  location: { hash: '' },
  sessionStorage: { getItem: () => null },
  document: {
    querySelector: selector => fields[selector] || field,
    // Showing keys adds a second .tool-entry outside the MCP list.
    querySelectorAll: selector => selector === '.tool-entry' ? [...servers, {}] : [],
  },
};
runInNewContext(readFileSync(new URL('../web/app.js', import.meta.url), 'utf8'), page);
const settings = JSON.parse(JSON.stringify(page.readSettings()));
assert.deepEqual(settings.mcp, [{
  name: 'home', url: 'http://home/mcp', token: '********', enabled: true, allow: ['lamp', 'door'],
}]);
assert.equal(settings.idle_seconds, 30);
assert.equal(settings.continuation_seconds, 75);
fields['#continuation_seconds'].value = '0';
assert.equal(page.readSettings().continuation_seconds, 0);
assert.deepEqual(settings.wake_phrases, ['hey jarvis', 'okay computer']);
assert.equal(settings.instructions, 'Keep spacing.\n');
servers.pop();
assert.equal(page.readSettings().mcp.length, 0);
