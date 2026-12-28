package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// jsFunction cuts one top-level function out of a file of the web page.
func jsFunction(t *testing.T, src, head string) string {
	t.Helper()
	i := strings.Index(src, head)
	if i < 0 {
		t.Fatalf("%q is gone from the page", head)
	}
	j := strings.Index(src[i:], "\n}\n")
	if j < 0 {
		t.Fatalf("%q has no end", head)
	}
	return src[i : i+j+3]
}

// runJS runs code of the web page in Node. A throw fails the test.
func runJS(t *testing.T, script string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is not installed")
	}
	file := filepath.Join(t.TempDir(), "page.js")
	if err := os.WriteFile(file, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, file).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

// Names of Wi-Fi networks come from whoever is nearby, names of parts from the print file. A
// name that looks like a piece of a web page must stay a name.
func TestNamesFromOutsideStayTextOnTheWebPage(t *testing.T) {
	app := webSource(t, "app.js")
	runJS(t, `
const made = [];
const list = { children: [], html: [], set innerHTML(v) { this.html.push(v); }, set textContent(v) { this.children = []; },
  appendChild(c) { this.children.push(c); } };
const ssid = { value: '' };
const document = { getElementById: id => id === 'wifiScanList' ? list : ssid,
  createElement: tag => { const e = { tag }; made.push(e); return e; } };
let answer = { networks: ['<img src=x onerror=alert(1)>', "it's \"ours\"", 'plain'] };
const toast = () => {};
const apiGet = async () => { if (answer instanceof Error) throw answer; return answer; };
`+jsFunction(t, app, "async function scanWifi() {")+jsFunction(t, app, "function esc(s) {")+`
(async () => {
  await scanWifi();
  if (list.html.some(h => h.includes('img') || h.includes('ours'))) throw new Error('a name went in as a piece of the page: ' + list.html);
  if (list.children.length !== 3) throw new Error(list.children.length + ' buttons');
  for (const [i, name] of answer.networks.entries()) {
    const b = list.children[i];
    if (b.textContent !== name) throw new Error('button ' + i + ' shows ' + b.textContent);
    b.onclick();
    if (ssid.value !== name) throw new Error('a click gave ' + ssid.value);
  }
  answer = { networks: [] };
  await scanWifi();
  if (list.children.length !== 0 || !list.html.join('').includes('No networks')) throw new Error('an empty list is not said');
  answer = new Error('no answer');
  await scanWifi(); // must not throw
  if (esc('<b a="1">&\'') !== '&lt;b a=&quot;1&quot;&gt;&amp;&#39;') throw new Error('esc: ' + esc('<b a="1">&\''));
})().catch(e => { console.error(e); process.exit(1); });
`)
	// The parts of a print: the name is shown through esc, and the button passes a number.
	chips := jsFunction(t, app, "function drawPlateObjects(d) {")
	if !strings.Contains(chips, "esc(o.name)") || strings.Contains(chips, "${o.name}") || !strings.Contains(chips, "excludeObjectAt(${i})") {
		t.Error("the names of parts go into the page as they are")
	}
}

// A printer that is slow to answer is not asked again before it has answered, and a printer that
// does not answer at all gives an error instead of a button that stays switched off.
func TestTheWebPageAsksOneThingAtATime(t *testing.T) {
	runJS(t, `
let asked = 0, finish;
const document = { hidden: false, addEventListener() {} };
const pollState = () => { asked++; return new Promise((ok, bad) => { finish = { ok, bad }; }); };
const loadTimelapses = () => {};
const setInterval = () => {};
`+jsFunction(t, webSource(t, "calibrate.js"), "let polling = false;")+`
let fetch = async () => { throw new Error('offline'); };
`+jsFunction(t, webSource(t, "app.js"), "async function apiPost(url, body) {")+`
(async () => {
  pollTick(); pollTick(); pollTick();
  if (asked !== 1) throw new Error(asked + ' questions at once');
  finish.ok();
  await new Promise(r => setTimeout(r, 5));
  pollTick();
  if (asked !== 2) throw new Error('no new question after the answer: ' + asked);
  finish.bad(new Error('gone')); // an answer that fails must not block the next one
  await new Promise(r => setTimeout(r, 5)).catch(() => {});
  pollTick();
  if (asked !== 3) throw new Error('no new question after a failed one: ' + asked);
  document.hidden = true;
  finish.ok();
  await new Promise(r => setTimeout(r, 5));
  pollTick();
  if (asked !== 3) throw new Error('asked although nobody looks');

  let r = await apiPost('/x', { a: 1 });
  if (!r.error || !r.error.message.includes('did not answer')) throw new Error('offline gave ' + JSON.stringify(r));
  fetch = async () => ({ json: async () => { throw new Error('<html>'); } });
  r = await apiPost('/x');
  if (!r.error) throw new Error('an answer that is no JSON gave ' + JSON.stringify(r));
  fetch = async (url, opt) => ({ json: async () => ({ result: opt.body }) });
  r = await apiPost('/x', { a: 1 });
  if (r.result !== '{"a":1}') throw new Error('a good answer gave ' + JSON.stringify(r));
})().catch(e => { console.error(e); process.exit(1); });
process.on('unhandledRejection', () => {});
`)
}
