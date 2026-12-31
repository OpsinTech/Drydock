package web

import (
	"os/exec"
	"testing"
)

// A rename or a recursive delete has to refresh VS Code's explorer and open
// tabs. The tree cache is dropped at the end of the operation, so the change
// events must be computed before that, otherwise a rename emits nothing at all.
func TestWorkspaceFSDeleteAndRenameEmitEvents(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := `
const assert=require('node:assert/strict'),fs=require('node:fs');
const source=fs.readFileSync('extensions/agentflow-workspace/extension.js','utf8');
const fn=source.slice(source.indexOf('function origin('),source.indexOf('class AgentFlowBaseFS'));
// workspaceUri lives further down the file, so pull it in explicitly.
const uriFn=source.slice(source.indexOf('function workspaceUri('),source.indexOf('function changeResourceDecorations('));

class EventEmitter { constructor(){this.events=[];this.event=()=>{}} fire(value){this.events.push(...value)} dispose(){} }
const uriFor=(value)=>({scheme:value.scheme||'agentflow',authority:value.authority,path:value.path,query:value.query||''});
const vscode={
 EventEmitter,
 Uri:{from:uriFor,parse:value=>value},
 ThemeColor:class{constructor(id){this.id=id}},
 FileType:{Unknown:0,File:1,Directory:2,SymbolicLink:64},
 FileChangeType:{Changed:1,Created:2,Deleted:3},
 Disposable:class{constructor(fn){this.fn=fn}dispose(){this.fn?.()}},
 FileSystemError:{Unavailable:m=>new Error(m),FileNotFound:m=>new Error(m||'not found'),NoPermissions:()=>new Error('no permissions'),FileIsADirectory:m=>new Error(m||'directory')},
 workspace:{workspaceFolders:[{uri:{path:'/',query:''}}],getConfiguration:()=>({get:()=>undefined})},
 window:{showWarningMessage:async()=>undefined},
};
const self={location:{origin:'http://test'}};
let requests=[],responder=null;
const fetch=async(url,opts={})=>{requests.push({url,method:opts.method||'GET',body:opts.body?JSON.parse(opts.body):null});return responder?responder(url,opts):{ok:true,status:200,json:async()=>({})}};
eval(fn+'\n'+uriFn+'\nglobalThis.AgentFlowFS=AgentFlowFS;');

const uri=(path)=>({scheme:'agentflow',authority:'run',path:'/'+path,query:'',with(part){return {...this,...part}}});
async function makeFS(tree){
 const fsx=new AgentFlowFS('run');
 fsx._tree=tree;
 fsx._versions.set('src/app.js','sha-a');
 fsx._versions.set('src/lib/util.js','sha-b');
 fsx._versions.set('src/lib/deep/x.js','sha-c');
 fsx._versions.set('readme.md','sha-d');
 return fsx;
}

(async()=>{
 // 1. recursive delete of a directory keeps emitting per-child changes
 {
  const fsx=await makeFS([
   {path:'src',type:'directory',name:'src'},
   {path:'src/app.js',type:'file',name:'app.js'},
   {path:'src/lib',type:'directory',name:'lib'},
   {path:'src/lib/util.js',type:'file',name:'util.js'},
   {path:'readme.md',type:'file',name:'readme.md'},
  ]);
  requests=[];
  await fsx.delete(uri('src'),{recursive:true});
  assert.deepEqual(requests.map(r=>r.method),['DELETE'],'one delete request');
  const events=fsx._emitter.events;
  const deleted=events.filter(e=>e.type===3).map(e=>e.uri.path);
  assert.deepEqual([...deleted].sort(),['/src','/src/app.js','/src/lib','/src/lib/util.js'],'every removed entry is reported once');
  assert.equal(deleted.filter(p=>p==='/src').length,1,'the target itself is not reported twice');
  assert.equal(fsx._versions.has('src/app.js'),false);
  assert.equal(fsx._versions.has('src/lib/util.js'),false);
  assert.equal(fsx._versions.has('readme.md'),true,'unrelated versions survive');
  assert.equal(fsx._tree,null,'the cache is dropped after the change events');
 }

 // 2. directory rename with a warm cache moves every descendant
 {
  const fsx=await makeFS([
   {path:'src',type:'directory',name:'src'},
   {path:'src/app.js',type:'file',name:'app.js'},
   {path:'src/lib',type:'directory',name:'lib'},
   {path:'src/lib/util.js',type:'file',name:'util.js'},
  ]);
  await fsx.rename(uri('src'),uri('pkg'),{});
  const events=fsx._emitter.events;
  const created=events.filter(e=>e.type===2).map(e=>e.uri.path).sort();
  const deleted=events.filter(e=>e.type===3).map(e=>e.uri.path).sort();
  assert.deepEqual(created,['/pkg','/pkg/app.js','/pkg/lib','/pkg/lib/util.js'],'a rename reports the new paths');
  assert.deepEqual(deleted,['/src','/src/app.js','/src/lib','/src/lib/util.js'],'a rename reports the old paths');
  assert.equal(fsx._versions.has('src/lib/util.js'),false);
  assert.equal(fsx._versions.get('pkg/app.js'),'sha-a','the content hash follows the renamed file');
  assert.equal(fsx._versions.get('pkg/lib/util.js'),'sha-b','descendant hashes follow too');
  assert.equal(fsx._tree,null);
 }

 // 3. renaming without a warm cache still reports the pair
 {
  const fsx=await makeFS(null);
  await fsx.rename(uri('readme.md'),uri('docs.md'),{});
  const events=fsx._emitter.events;
  assert.deepEqual(events.map(e=>e.type), [3,2],'a cold rename still refreshes the tab');
  assert.equal(events[0].uri.path,'/readme.md');
  assert.equal(events[1].uri.path,'/docs.md');
  assert.equal(fsx._versions.has('readme.md'),false);
  // VS Code keeps the open buffer across a rename, so the next autosave still
  // sends the hash we read; without it the server sees a stale write (409).
  assert.equal(fsx._versions.get('docs.md'),'sha-d','the hash moves with the entry');
 }

 // 3b. overwriting a cached file with an uncached source drops the stale hash
 {
  const fsx=await makeFS(null);
  await fsx.rename(uri('new.md'),uri('readme.md'),{overwrite:true});
  assert.equal(fsx._versions.has('readme.md'),false,'the target no longer holds the old content');
 }

 // 4. createDirectory caches the new folder before dropping the tree
 {
  const fsx=await makeFS([{path:'src',type:'directory',name:'src'}]);
  // Snapshot the cache right before it is dropped, since _addTreeEntry builds
  // a new array instead of mutating the old one in place.
  const cached=[];
  fsx.invalidate=function(){cached.push((this._tree||[]).map(item=>item.path));this._tree=null;this._pending=null;};
  await fsx.createDirectory(uri('src/new'),{recursive:true});
  assert.deepEqual(fsx._emitter.events.map(e=>e.type),[2],'a new folder is reported');
  assert.deepEqual(cached.slice().map(list=>list.sort()),[['src','src/new']],'the warm cache learns the folder before it is dropped');
  assert.equal(fsx._tree,null);
 }

 // 5. a newly created empty directory stays visible even when the server tree
 //    prunes empty folders from /workspace/tree.
 {
  const fsx=new AgentFlowFS('run');
  fsx._api=async()=>({entries:[{path:'readme.md',type:'file',name:'readme.md',size:1}]});
  await fsx.createDirectory(uri('empty/sub'),{recursive:true});
  const entries=await fsx._entries();
  assert.ok(entries.some(item=>item.path==='empty'&&item.type==='directory'),'empty parent stays pinned');
  assert.ok(entries.some(item=>item.path==='empty/sub'&&item.type==='directory'),'empty leaf stays pinned');
  // delete unpins even with a cold tree
  await fsx.delete(uri('empty'),{recursive:true});
  const after=await fsx._entries();
  assert.ok(!after.some(item=>item.path==='empty'||item.path.startsWith('empty/')),'deleted folder disappears');
 }

 // 6. stale tree loads racing with invalidate() cannot overwrite newer state.
 {
  const fsx=new AgentFlowFS('run');
  let release;
  fsx._api=()=>new Promise(resolve=>release=resolve);
  const pending=fsx._entries();
  await new Promise(resolve=>setImmediate(resolve));
  fsx.invalidate();
  release({entries:[{path:'stale.txt',type:'file',name:'stale.txt'}]});
  await pending;
  assert.equal(fsx._tree,null,'a tree fetched before invalidate() must not be cached');
  fsx._api=async()=>({entries:[{path:'fresh.txt',type:'file',name:'fresh.txt'}]});
  const fresh=await fsx._entries();
  assert.deepEqual(fresh.map(item=>item.path),['fresh.txt'],'the next read fetches the fresh tree');
 }

 // 7. writeFile maps FileExists and fires Created for new files; same-path
 //    rename is a no-op.
 {
  const fsx=await makeFS([{path:'src/app.js',type:'file',name:'app.js'}]);
  fsx._tree=null;
  requests=[];
  responder=async()=>({ok:true,status:200,json:async()=>({sha256:'sha-new'})});
  const payload=new TextEncoder().encode('hello');
  await fsx.writeFile(uri('src/created.js'),payload,{create:true,overwrite:false});
  assert.equal(fsx._emitter.events.at(-1).type,2,'a new file emits Created');
  assert.equal(fsx._versions.get('src/created.js'),'sha-new');
  // createFile (create+overwrite:false) on an existing file with no cached hash
  fsx._tree=[{path:'src/created.js',type:'file',name:'created.js'}];
  fsx._versions.delete('src/created.js');
  responder=async()=>({ok:false,status:409,json:async()=>({error:'目标已存在'})});
  await assert.rejects(()=>fsx.writeFile(uri('src/created.js'),payload,{create:true,overwrite:false}),err=>err.code==='FileExists'||/目标已存在/.test(err.message));
  // rename to the same path does not call the server or fire events
  const beforeCalls=requests.length;
  const beforeEvents=fsx._emitter.events.length;
  responder=async()=>{throw new Error('same-path rename must not hit the server')};
  await fsx.rename(uri('src/app.js'),uri('src/app.js'),{});
  assert.equal(requests.length,beforeCalls,'same-path rename does not issue requests');
  assert.equal(fsx._emitter.events.length,beforeEvents,'same-path rename emits no events');
  responder=null;
 }
})().catch(err=>{console.error(err);process.exitCode=1});
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("workspace fs events: %v\n%s", err, output)
	}
}
