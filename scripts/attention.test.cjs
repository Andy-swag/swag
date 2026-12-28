const test = require("node:test");
const assert = require("node:assert/strict");
const vm = require("node:vm");
const fs = require("node:fs");

function load(globals) {
  const env = {window:null,document:{hidden:true},clearTimeout,setTimeout,...globals};
  env.window = env;
  vm.runInNewContext(fs.readFileSync("web/attention.js","utf8"),env);
  return env.SwagAttention;
}

test("only a new wait alerts, and settling or reusing the pane retracts it", () => {
  const alerts = [];
  class Notification {
    static permission = "granted";
    constructor(_,opts) { this.body = opts.body; alerts.push(this); }
    close() { this.closed = true; }
  }
  const a = load({Notification}).create({
    enabled:()=>true, inChat:()=>false, current:()=>null, title:x=>x.name
  });
  const old = {id:"e1",at:"1"}, card = {id:"e2",at:"2",approval:true,summary:"private draft"};
  a.cards([old]);
  a.cards([old,{id:"e0",quiet:true}]);
  assert.equal(alerts.length,0);
  a.cards([old,card]);
  a.cards([old,card]);
  assert.equal(alerts.length,1);
  assert.doesNotMatch(alerts[0].body,/private draft/);
  a.cards([old]);
  assert.ok(alerts[0].closed);
  a.cards([old,card]);
  assert.equal(alerts.length,1);

  const pane = {pane_id:"p1",workspace_id:"w1",name:"build",status:"blocked"};
  const asks = new Map();
  a.panes([{...pane,status:"working"}],asks);
  a.panes([pane],asks);
  a.question(pane,{question:"first"});
  a.question(pane,{question:"first"});
  assert.equal(alerts.length,2);
  a.question(pane,{question:"second"});
  assert.ok(alerts[1].closed);
  asks.set("p1",{});
  a.panes([{...pane,workspace_id:"w2"}],asks);
  assert.ok(alerts[2].closed);
  assert.equal(alerts.length,3);
  assert.equal(asks.size,0);
});

test("a suspended stream uses its last cursor and rejects stale frames", () => {
  const sources = [], seen = [];
  class EventSource {
    static CLOSED = 2;
    constructor(url) { this.url = url; sources.push(this); }
    addEventListener(type,callback) { this[type] = callback; }
    close() { this.readyState = 2; }
  }
  const stream = load({EventSource}).stream({connected() {},snapshot:s=>seen.push(s.n)});
  stream.connect();
  sources[0].super({lastEventId:"hub:e4",data:'{"n":1}'});
  stream.stop();
  stream.connect();
  stream.connect();
  assert.equal(sources.length,2);
  assert.equal(sources[1].url,"/api/events?after=hub%3Ae4");
  sources[0].super({lastEventId:"hub:e2",data:'{"n":2}'});
  assert.deepEqual(seen,[1]);
  stream.stop(true);
  stream.connect();
  assert.equal(sources[2].url,"/api/events");
});
