package web

import (
	"os/exec"
	"testing"
)

// The terminal stream has to surface the server's own error text and must not
// tear the shell down when the socket drops: the backend holds the PTY for a
// grace window, so a dropped stream falls back to polling the same terminal.
func TestWorkspaceTerminalWebSocketErrorAndFallback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert=require('node:assert/strict'),fs=require('node:fs');
const source=fs.readFileSync('extensions/agentflow-workspace/extension.js','utf8');
const fn=source.slice(source.indexOf('function registerWorkspaceTerminal('),source.indexOf('\nfunction activate('));
const tick=()=>new Promise(resolve=>setImmediate(resolve));

async function harness(respond){
 let callback,pty;const writes=[],exits=[],errors=[],calls=[],timers=[],sockets=[];
 class EventEmitter { constructor(){this.event=()=>{}} fire(value){(typeof value==='number'?exits:writes).push(value)} dispose(){} }
 class FakeSocket {
   constructor(url){this.url=String(url);this.handlers=new Map();this.closed=false;sockets.push(this)}
   addEventListener(type,fn){this.handlers.set(type,fn)}
   send(payload){this.sent=payload}
   close(){this.closed=true}
   emit(type,payload){this.handlers.get(type)?.(payload)}
 }
 const vscode={EventEmitter,commands:{registerCommand:(name,cb)=>{callback=cb;return{}}},window:{createTerminal:opts=>{pty=opts.pty;return{show(){},dispose(){}}},showErrorMessage:message=>errors.push(message)}};
 const workspaceText=zh=>zh;
 const origin=()=>'http://test';
 const fetch=async(url,opts)=>{const req=JSON.parse(opts.body);calls.push(req);return respond(req)};
 const setTimeout=(cb,delay)=>{if(delay===150){timers.push(cb);return 1}if(delay>=1000)return 2;queueMicrotask(cb);return 3};
 const clearTimeout=()=>{};
 const WebSocket=FakeSocket;
 eval(fn);registerWorkspaceTerminal({subscriptions:[]},'run');callback();
 return {pty,writes,exits,errors,calls,timers,sockets};
}
const ok=body=>({ok:true,status:200,json:async()=>body});
const b64=text=>Buffer.from(String(text)).toString('base64');

(async()=>{
 // 1. A server-side stream error keeps its own message.
 {
  const h=await harness(async req=>ok(req.operation==='open'?{id:'shell'}:{}));
  const opening=h.pty.open({columns:80,rows:24});
  await tick();
  assert.equal(h.sockets.length,1,'the terminal should try the stream first');
  h.sockets[0].emit('open',{});
  await opening;
  h.sockets[0].emit('message',{data:JSON.stringify({type:'error',error:'custom boom'})});
  await tick();
  assert.equal(h.errors.length,1,'one failure is reported');
  assert.match(h.errors[0],/custom boom/,'the server error text is not replaced by a generic one');
  assert.match(h.writes.join(''),/custom boom/,'the terminal keeps the reason visible');
  assert.equal(h.sockets[0].closed,true,'the failed stream is closed');
  assert.equal(h.calls.filter(x=>x.operation==='close').length,1,'the dead shell is released');
 }

 // 2. A dropped stream resumes through polling instead of killing the shell.
 {
  const h=await harness(async req=>ok(req.operation==='open'?{id:'shell'}:{data:b64('resumed'),exited:true}));
  const opening=h.pty.open({columns:80,rows:24});
  await tick();
  h.sockets[0].emit('open',{});
  await opening;
  h.sockets[0].emit('close',{});
  await tick();await tick();
  assert.equal(h.calls.filter(x=>x.operation==='close').length,0,'a dropped stream must not close the PTY');
  assert.equal(h.calls.filter(x=>x.operation==='read').length,1,'the terminal polls the same shell instead');
  assert.equal(h.errors.length,0,'a transient drop is not an error');
  assert.match(h.writes.join(''),/resumed/,'output produced during the drop still arrives');
 }
})().catch(err=>{console.error(err);process.exitCode=1});
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("terminal stream fallback: %v\n%s", err, output)
	}
}
