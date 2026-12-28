const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const {randomBytes} = require('node:crypto');
const {spawnSync} = require('node:child_process');

test('Git hooks check staged content and every outgoing revision without echoing values', t => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(),'swag-hooks-'));
  t.after(() => fs.rmSync(tmp,{recursive:true,force:true}));
  const cwd = path.join(tmp,'work');
  const remote = path.join(tmp,'remote.git');
  const marker = randomBytes(18).toString('hex');
  const fake = 'gh' + 'p_' + marker;
  const env = {PATH:process.env.PATH, HOME:tmp, GIT_CONFIG_NOSYSTEM:'1', GIT_ALLOW_PROTOCOL:'file'};
  fs.mkdirSync(cwd);
  function run(cmd,args,blocked = false,input = '') {
    const r = spawnSync(cmd,args,{cwd,env,input,encoding:'utf8',timeout:15000});
    const output = r.stdout + r.stderr;
    assert.ok(!output.toLowerCase().includes(marker),'sensitive value printed');
    assert.equal(r.status === 0,!blocked,cmd+' '+args[0]);
    if (blocked) assert.ok(output.includes('Swag: blocked.'),'failed for the wrong reason');
    return r.stdout.trim();
  }
  const git = (...args) => run('git',args);
  const denied = (...args) => run('git',args,true);
  const write = text => fs.writeFileSync(path.join(cwd,'note.md'),text);
  git('init','-b','main');
  git('init','--bare',remote);
  git('config','user.name','Swag');
  git('config','user.email','test@users.noreply.github.com');
  git('remote','add','origin',remote);
  fs.cpSync(path.join(__dirname,'../.githooks'),path.join(cwd,'.githooks'),{recursive:true});
  fs.mkdirSync(path.join(cwd,'scripts'));
  for (const file of ['check-sensitive.cjs','install-hooks.sh']) {
    fs.copyFileSync(path.join(__dirname,file),path.join(cwd,'scripts',file));
  }
  run('sh',['scripts/install-hooks.sh']);
  const local = path.join(cwd,'.git','swag-private-terms');
  fs.writeFileSync(local,marker+'\n',{mode:0o600});
  write(marker.toUpperCase());
  run('node',['scripts/check-sensitive.cjs','verify'],true);
  fs.unlinkSync(local);
  write('safe');
  const privateFile = path.join(cwd,'.env.local');
  fs.writeFileSync(privateFile,'');
  run('node',['scripts/check-sensitive.cjs','verify'],true);
  fs.unlinkSync(privateFile);
  write(fake);
  git('add','note.md');
  write('clean');
  denied('commit','-m','bad index');
  run('node',['scripts/check-sensitive.cjs','verify'],true);
  git('add','note.md');
  run('git',['commit','-F','-'],true,fake);
  write(fake);
  run('node',['scripts/check-sensitive.cjs','verify'],true);
  git('commit','-m','clean index');
  write('clean');
  git('push','origin','main');

  // A private intermediate revision still goes over the wire even with a clean tip.
  const tree = git('write-tree');
  write(fake);
  git('add','note.md');
  const leak = git('commit-tree',git('write-tree'),'-p','HEAD','-m','temporary');
  const clean = git('commit-tree',tree,'-p',leak,'-m','removed');
  denied('push','origin',clean+':refs/heads/main');
  denied('push','origin','main:refs/heads/clean',clean+':refs/heads/topic');
  run('git',['tag','-a','release','-F','-'],false,fake);
  denied('push','origin','refs/tags/release');
  assert.equal(git('ls-remote','--heads','origin'),git('rev-parse','HEAD')+'\trefs/heads/main');
});
