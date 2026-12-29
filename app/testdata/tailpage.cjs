// Runs the Tail page's own script against a minimal fake page. A hidden browser
// tab gets no animation frames, so lines pile up until it is shown again.
// Usage: node tailpage.cjs templates.go
const fs = require('fs'), vm = require('vm'), assert = require('assert');

const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const streamURL = {{');
const script = src.slice(start, src.indexOf('</script>', start)).replace('{{.StreamURL}}', '"/x"');

class El {
  constructor() { this.children = []; this.style = {}; this.scrollHeight = this.scrollTop = this.clientHeight = 0; }
  addEventListener() {}
  appendChild(c) {
    for (const n of c.fragment ? c.children.splice(0) : [c]) { n.parent = this; this.children.push(n); }
  }
  removeChild(c) {
    if (c.parent !== this) throw new Error('NotFoundError: not a child of this node');
    this.children.splice(this.children.indexOf(c), 1);
    c.parent = null;
  }
}
const els = {};
let frames = [], stream;
vm.runInNewContext(script, {
  document: {
    getElementById: id => els[id] ??= new El(),
    createElement: () => new El(),
    createDocumentFragment: () => Object.assign(new El(), { fragment: true }),
  },
  requestAnimationFrame: f => frames.push(f),
  setTimeout, clearTimeout, location: {},
  EventSource: class { constructor() { stream = this; } addEventListener() {} close() {} },
});
const send = (n, name) => stream.onmessage({ lastEventId: '1', data: Array.from({ length: n }, (_, i) => name + i).join('\n') });
const frame = () => frames.splice(0).forEach(f => f());
const shown = () => els['log-output'].children;

send(200, 'old');
frame();
assert.strictEqual(shown().length, 200);
for (let i = 0; i < 50; i++) send(100, `hidden${i}-`);
frame();
assert.strictEqual(shown().length, 2000, 'shows the newest 2000 lines after being hidden');
assert.strictEqual(shown()[1999].textContent, 'hidden49-99');
assert.match(els['line-count'].textContent, /^5200 lines/);
send(5, 'new');
frame();
assert.strictEqual(shown().length, 2000);
assert.strictEqual(shown()[1999].textContent, 'new4');
