// Run: node zip.test.js   (writes a zip and verifies it with the system unzip)
const { makeZip } = require('./zip.js');
const fs = require('fs'), os = require('os'), path = require('path');
const { execFileSync } = require('child_process');

const files = [
  { path: 'assets/images/hero.webp', bytes: new Uint8Array(Array.from({ length: 5000 }, (_, i) => i % 251)) },
  { path: 'assets/images/hero-800.webp', bytes: new Uint8Array([1, 2, 3]) },
  { path: 'assets/images/ünï.png', bytes: new Uint8Array(0) },
];
const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'ziptest-'));
const zipPath = path.join(dir, 't.zip');
fs.writeFileSync(zipPath, makeZip(files));
// Verify with Python's zipfile (strict about CRCs and names).
fs.writeFileSync(path.join(dir, 'expect.json'), JSON.stringify(files.map(f => ({ path: f.path, bytes: Array.from(f.bytes) }))));
execFileSync('python3', ['-I', '-c', `
import json, sys, zipfile
exp = json.load(open(sys.argv[2]))
z = zipfile.ZipFile(sys.argv[1])
assert z.testzip() is None, "bad CRC"
assert [i.filename for i in z.infolist()] == [e["path"] for e in exp], "name order"
for e in exp:
    assert z.read(e["path"]) == bytes(e["bytes"]), "content " + e["path"]
`, zipPath, path.join(dir, 'expect.json')], { stdio: 'inherit' });
console.log('zip.js OK');
