#!/usr/bin/env node
// Offline check. Never print matching text, raw Git diagnostics or unchecked paths.
'use strict';
const fs = require('node:fs');
const path = require('node:path');
const {execFileSync} = require('node:child_process');

const rules = [
  ['private key', /-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY-----/],
  ['provider credential', /(?:gh[pousr]_|github_pat_|glpat-|sk-|clp_|apv_|AIza|xox[baprs]-)[A-Za-z0-9_-]{16,}|(?:AKIA|ASIA)[A-Z0-9]{16}/],
  ['auth header', /\bBearer[ \t]+[\w.+/=-]{16,}|\bBasic[ \t]+[A-Za-z0-9+/]{20,}={0,2}|\b(?:Set-)?Cookie:[ \t]*[\w.-]+=[^\s;'"]{8,}/i],
  ['signed token', /eyJ[\w-]{8,}\.eyJ[\w-]{8,}\.[\w-]{8,}/],
  ['credential in URL', /[a-z][a-z0-9+.-]{1,15}:\/\/[^/\s:@]{1,100}:[^/\s@]+@|[?&](?:access_token|token|api_key|key|secret|t|pair)=[\w.+/%-]{12,}/i],
  ['messaging ID or webhook', /\b(?:cli|ou|om|oc|on|ox)_[a-z0-9]{12,}\b|\/bot\/v2\/hook\/[\da-f-]{20,}|hooks\.slack\.com\/services\/[A-Za-z0-9/]{12,}/i],
  ['private document', /https?:\/\/(?!example\.|open\.)[\w-]+\.(?:feishu\.cn|larkoffice\.com|larksuite\.com)\/(?:docx?|wiki|sheets|base|drive)\//i],
  ['personal path', /(?:\/(?:Users|home)\/|[A-Za-z]:[\\/]Users[\\/])(?!(?:dev|alice|alex|bob|user|example|demo|test|[a-z])(?:[\\/\s'"#]|$))[\w.-]+[\\/]|\/(?:private\/)?var\/folders\/[\w-]{2}\/[\w-]{10,}/i],
  ['email address', /[\w.+-]{1,80}@(?!users\.noreply\.github\.com\b|noreply\.github\.com\b|example\.(?:org|com|net)\b|[\w.-]{1,80}\.(?:test|invalid|example)\b)[a-z0-9.-]{1,80}\.[a-z]{2,}\b/i],
  ['private network address', /\b(?!(?:10\.0\.0\.[59]|192\.168\.1\.50):7788\b)(?:10\.\d{1,3}|192\.168|172\.(?:1[6-9]|2\d|3[01]))\.\d{1,3}\.\d{1,3}\b(?!\.\d)/],
  ['literal credential', /\b(?:[\w-]{0,48}(?:token|password|passwd|secret|api[_-]?key|access[_-]?key)|authorization|cookie)["'\x60]?[ \t]*(?::=?|=)[ \t]*(?!["'\x60]?(?:(?:test-secret-token|secret-(?:test-)?tok)|tok_dup_\d+|your[-_]api[-_]key|placeholder)["'\x60]?(?:[\s,;}]|$))(?:(["'\x60])[^\s"'\x60$]{10,}\1|[a-z0-9_+/-]{12,}={0,2}(?=[\s;,}\]]|$))/im],
];

const privateFile = /(?:^|\/)(?:swag-private-terms|\.swag|\.ssh|\.aws|\.env(?:\.(?!(?:example|sample|template)$)[^/]*)?|\.netrc|\.npmrc|id_(?:rsa|ed25519|ecdsa|dsa)|(?:profiles|node|credentials|secrets?|service[-_]account)\.json|[^/]+\.(?:pem|key|p12|pfx|jks|sqlite3?|db)(?:-wal|-shm)?)(?:\/|$)/i;
let privateTerms = [];
let found = 0;
function report(where, kind) {
  if (++found <= 12) console.error('Swag: %s [%s]', where, kind);
}

function match(text) {
  for (const [kind, re] of rules) if (re.test(text)) return kind;
  if (privateTerms.length) {
    const lower = text.toLowerCase();
    if (privateTerms.some(term => lower.includes(term))) return 'private local term';
  }
}

function filename(name) {
  if (privateFile.test(name) || match(name) || /[\x00-\x1f\x7f]/.test(name)) {
    report('<redacted path>', 'private file or path');
    return '<redacted path>';
  }
  return name;
}

function inspect(bytes, where) {
  const text = bytes.toString(bytes[0] === 0xff && bytes[1] === 0xfe ? 'utf16le' : 'utf8');
  if (!match(text)) return;
  const lines = text.split('\n');
  const before = found;
  for (let i = 0; i < lines.length && found < 12; i++) {
    const kind = match(lines[i]);
    if (kind) report(where + ':' + (i+1), kind);
  }
  if (before === found) report(where, 'sensitive data');
}

function git(args, input) {
  return execFileSync('git', ['--no-replace-objects', ...args], {
    input, stdio:['pipe','pipe','pipe'], maxBuffer:64 * 1024 * 1024,
    env:{...process.env, GIT_NO_LAZY_FETCH:'1'}
  });
}
const paths = args => git(args).toString().split('\0').filter(Boolean);
const oidRE = /^(?:[0-9a-f]{40}|[0-9a-f]{64})$/;

function checkObjects(objects) {
  // Length-prefixed records keep binary data and unusual filenames out of the protocol.
  for (let start = 0; start < objects.length; start += 32) {
    const group = objects.slice(start,start+32);
    const buf = git(['cat-file','--batch'], group.map(o=>o.id).join('\n')+'\n');
    let pos = 0;
    for (const {id,where} of group) {
      const end = buf.indexOf(10,pos);
      const [oid,type,n] = buf.toString('ascii',pos,end).split(' ');
      if (end < 0 || oid !== id || !/^\d+$/.test(n)) throw Error();
      const content = buf.subarray(end+1,end+1+Number(n));
      pos = end+2+Number(n);
      if (buf[pos-1] !== 10) throw Error();
      if (type === 'tree') {
        // A rename can introduce a private filename without introducing a new blob.
        for (let i = 0; i < content.length;) {
          const stop = content.indexOf(0,i);
          const space = content.indexOf(32,i);
          if (stop < 0 || space < i || space >= stop) throw Error();
          filename(content.toString('utf8',space+1,stop));
          i = stop + 1 + id.length / 2;
        }
      } else if (type === 'blob') inspect(content, where);
      else if (type === 'commit' || type === 'tag') inspect(content, type+' '+id.slice(0,10));
      else throw Error();
    }
  }
}

function index(stagedOnly) {
  const changed = stagedOnly && new Set(paths(['diff','--cached','--name-only','--no-renames','--diff-filter=ACMT','-z']));
  const blobs = [];
  for (const entry of paths(['ls-files','--stage','-z'])) {
    const tab = entry.indexOf('\t');
    if (tab < 0) throw Error();
    const name = entry.slice(tab+1);
    if (changed && !changed.has(name)) continue;
    const [mode,id,stage] = entry.slice(0,tab).split(' ');
    if (stage !== '0' || !oidRE.test(id)) throw Error();
    const where = filename(name);
    if (mode !== '160000') blobs.push({id,where});
  }
  checkObjects(blobs);
}

function worktree() {
  index(false);
  for (const name of new Set(paths(['ls-files','--modified','--others','--exclude-standard','-z']))) {
    const info = fs.lstatSync(name,{throwIfNoEntry:false});
    if (!info || info.isDirectory()) continue;
    if (info.size > 64 * 1024 * 1024) throw Error();
    if (!info.isFile() && !info.isSymbolicLink()) throw Error();
    const where = filename(name);
    inspect(info.isSymbolicLink() ? fs.readlinkSync(name,{encoding:'buffer'}) : fs.readFileSync(name), where);
  }
}

function push(remote) {
  const tips = new Set(), bases = new Set();
  for (const row of fs.readFileSync(0,'utf8').split('\n')) {
    if (!row) continue;
    const [local,tip,ref,base,...extra] = row.split(' ');
    if (!local || !ref || extra.length || !oidRE.test(tip) || !oidRE.test(base)) throw Error();
    if (/^0+$/.test(tip)) continue;
    if (match(ref)) report('<redacted ref>', 'private branch or tag name');
    tips.add(tip);
    if (!/^0+$/.test(base)) bases.add('^'+base);
  }
  if (!tips.size) return;
  // For a new branch, exclude only history already tracked on this remote.
  // A local-only branch or another remote is not evidence that a commit is public.
  const args = ['rev-list','--objects','--stdin'];
  if (!bases.size && /^[\w.-]+$/.test(remote)) args.push('--not','--remotes='+remote);
  const revs = [...tips,...bases].join('\n')+'\n';
  const objects = git(args,revs).toString().split('\n').filter(Boolean).map(row=>{
    const [id,...parts] = row.split(' ');
    if (!oidRE.test(id)) throw Error();
    const name = parts.join(' ');
    return {id,where:name ? filename(name) : 'object '+id.slice(0,10)};
  });
  checkObjects(objects);
}

function main(mode = 'verify', arg) {
  const dir = git(['rev-parse','--git-common-dir']).toString().trimEnd();
  const terms = path.join(dir,'swag-private-terms');
  try {
    privateTerms = fs.readFileSync(terms,'utf8').toLowerCase()
      .split(/\r?\n/).map(s=>s.trim()).filter(s=>s && !s.startsWith('#'));
  } catch (err) {
    if (err.code !== 'ENOENT') throw err;
  }
  switch (mode) {
    case 'verify': worktree(); break;
    case 'staged':
      for (const role of ['AUTHOR','COMMITTER']) inspect(git(['var','GIT_'+role+'_IDENT']),role.toLowerCase());
      index(true);
      break;
    case 'message': inspect(fs.readFileSync(arg),'commit message'); break;
    case 'push': push(arg); break;
    default: throw Error();
  }
  if (found) {
    console.error('Swag: blocked. Remove private data from the affected files, metadata and outgoing commits, then retry.');
    process.exitCode = 1;
  }
}

try {
  main(...process.argv.slice(2));
} catch {
  console.error('Swag: sensitive-data check could not finish. Check Git objects, remote history and file access before retrying.');
  process.exitCode = 2;
}
