package web

import (
	"os/exec"
	"testing"
)

// A host message ("open this file in the IDE") can arrive before the workbench
// finishes booting. The queue that holds it must be drained as soon as the
// workbench exists, not only when the next message shows up.
func TestVSCodeFlushesQueuedCommandsAfterWorkbenchReady(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert = require('node:assert/strict');
const { createDOM } = require('./hui_fake_dom.js');

(async () => {
  const dom = createDOM();
  const { document, window } = dom;
  const host = dom.html('<div id="workbench"></div>');
  host.before = node => document.body.insertBefore(node, host);
  const appendChild = document.head.appendChild.bind(document.head);
  document.head.appendChild = node => {
    appendChild(node);
    if (node.tagName === 'SCRIPT' || node.tagName === 'LINK') queueMicrotask(() => node.onload());
    return node;
  };

  let startWorkbench;
  const commands = [];
  window.URLSearchParams = URLSearchParams;
  window.navigator = { language: 'zh-CN' };
  window.localStorage = { getItem: () => 'zh-CN' };
  window.location = new URL('https://ide.test/vscode.html?run=test&embed=1&file=src/init.js&line=4');
  window.require = (_modules, start) => {
    startWorkbench = () => start({
      create() {},
      commands: { executeCommand: (command, ...args) => {
        if (command === 'agentflow.workspaceReady') return undefined;
        commands.push({ command, args });
      } }
    }, { URI: { from: value => value, parse: value => value } });
  };
  window.require.config = () => {};
  window.setInterval = () => 1;
  window.clearInterval = () => {};
  window.fetch = async url => {
    const response = body => ({ ok: true, json: async () => body });
    switch (url) {
      case '/api/runs/test/workspace':
        return response({ available: true, readOnly: false });
      case '/api/runs/test/workspace/use':
        return response({});
      case '/api/runs/test/workspace/preparation':
        return response({ status: 'ready' });
      case '/api/runs/test/workspace/tree?path=':
        return response({ entries: [{ path: 'readme.md', type: 'file' }] });
      case '/api/runs/test/workspace/file?path=readme.md':
        return response({ content: '# Safe text' });
      default:
        throw new Error('Unexpected request ' + url);
    }
  };
  dom.load('boot.js');
  dom.load('vscode.js');
  await dom.settle();
  assert.equal(typeof startWorkbench, 'function', 'the workbench should hand back a start function');

  // Queue a host message before the workbench exists: it must survive until
  // the editor is ready instead of being dropped by the queue check.
  const message = dom.event('message', {
    origin: 'https://ide.test',
    data: { type: 'agentflow-vscode-host', action: 'openFile', path: 'src/app.js', line: 9 },
  });
  window.dispatchEvent(message);
  assert.deepEqual(commands, [], 'a command issued before the workbench boots has to wait');

  startWorkbench();
  await dom.settle();

  const opened = commands.filter(item => item.command === 'agentflow.openFile');
  assert.equal(opened.length, 2, 'both the URL target and the queued host message should open');
  // Compare through JSON: the recorded payloads come from the vm realm, so a
  // strict deep-equal would fail on the prototype alone.
  assert.equal(JSON.stringify(opened[0].args), JSON.stringify([{ path: 'src/init.js', line: 4 }]), 'the ?file= target opens first');
  assert.equal(JSON.stringify(opened[1].args), JSON.stringify([{ path: 'src/app.js', line: 9 }]), 'the queued host message is not dropped');
})().catch(error => { console.error(error); process.exitCode = 1; });
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("queued IDE commands: %v\n%s", err, output)
	}
}
