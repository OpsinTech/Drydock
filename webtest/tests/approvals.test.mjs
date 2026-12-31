import test from 'node:test';
import assert from 'node:assert/strict';
import { loadApp, settle } from '../lib/load-app.mjs';

test('approval helpers explain gates, failures, pauses, and contextual payloads', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const result = app.evaluate(`
    (() => {
      const run={id:'approval-run',status:'waiting',workflowId:'flow-1',pauseRequested:false,
        workflowSnapshot:{id:'flow-1',name:'交付 LOOP',version:1,revision:1,nodes:[
          {id:'build',name:'构建',type:'script'},
          {id:'review',name:'人工验收',type:'approval',rejectTo:'build',taskPrompt:'检查测试结果'},
          {id:'ship',name:'发布',type:'agent'}],
          edges:[{source:'build',target:'review'},{source:'review',target:'ship'}]},
        nodes:{build:{status:'succeeded'},review:{status:'waiting_approval',gateResult:{decision:'human',actionRequired:'检查截图',
          reason:'视觉差异',summary:'需要确认',findings:[{title:'按钮颜色',evidence:'截图 1'}]}}}};
      state.data.runs=[run];state.activeRun=run;
      return {
        waiting:waitingNodeId(run),
        reason:approvalWaitReason(run,'review'),
        sections:humanGateSectionsHTML(run.nodes.review,run,run.workflowSnapshot.nodes[1]),
        buttons:waitingActionButtons(run.id,'review',run.nodes.review,run.workflowSnapshot.nodes[1],run.workflowSnapshot.nodes),
        context:withHumanContext({nodeId:'review',reason:'人工确认',context:'请保留日志'}),
        paused:pausedRunPanelHTML({...run,pauseRequested:true,nodes:{review:{status:'waiting_approval',activity:'用户暂停'}}}),
        recovery:failedNodeRecoveryCalloutHTML(run.id,{id:'build',name:'构建',type:'script'},{error:'exit 1'}),
        agentRecovery:failedNodeRecoveryCalloutHTML(run.id,{id:'ship',name:'发布',type:'agent'},
          {error:'CodeBuddy API Key invalid',gateResult:{decision:'pass',summary:'已实现',findings:[{title:'校验',evidence:'失败'}]}}),
        callout:approvalCalloutHTML(run.workflowSnapshot.nodes[1],run.nodes.review,run.workflowSnapshot.nodes),
        retryPanel:failedResumePanelHTML({...run,status:'failed',nodes:{build:{status:'failed'}},
          workflowSnapshot:{...run.workflowSnapshot,nodes:[{id:'build',name:'构建',type:'script'}]}}),
        pausedNodes:pausedWorkflowNodes({...run,pauseRequested:true,nodes:{review:{status:'waiting_approval',activity:'用户暂停'}}}).map(n=>n.id),
        refresh:refreshRunSOPButtonHTML({...run,status:'waiting'})
      };
    })()
  `);
  assert.equal(result.waiting, 'review');
  assert.match(result.reason, /「构建」已完成/);
  assert.match(result.reason, /确认后继续「发布」/);
  assert.match(result.sections, /检查截图|视觉差异|按钮颜色|截图 1/);
  assert.match(result.buttons, /退回上游「构建」/);
  assert.match(result.context.reason, /人工补充上下文/);
  assert.match(result.paused, /运行已暂停/);
  assert.doesNotMatch(result.recovery, /data-pass-node|data-approve/);
  assert.match(result.recovery, /重试当前节点/);
  assert.match(result.agentRecovery, /重试当前节点/);
  assert.match(result.agentRecovery, /去配置 CodeBuddy API Key/);
  assert.match(result.callout, /等待人工确认/);
  assert.match(result.retryPanel, /重试失败节点/);
  assert.equal(JSON.stringify(result.pausedNodes), JSON.stringify(['review']));
});

test('paused scripts can only be skipped from advanced recovery and still require a usable route', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const run = {
    id: 'paused-script', status: 'waiting', pauseRequested: true,
    workflowSnapshot: {
      nodes: [{id:'route', name:'Route', type:'script'}, {id:'next', name:'Next', type:'script'}],
      edges: [{source:'route', target:'next', condition:{type:'route', values:['next']}}],
    },
    nodes: {route:{status:'waiting_approval', activity:'用户暂停'}},
  };
  for (const [edges, canPass] of [[run.workflowSnapshot.edges, false], [[], true]]) {
    const paused = {...run, workflowSnapshot:{...run.workflowSnapshot, edges}};
    const panel = app.document.createElement('div');
    panel.innerHTML = app.evaluate(`pausedRunPanelHTML(${JSON.stringify(paused)})`);
    assert.ok(panel.querySelector('[data-resume-paused]'));
    assert.equal(panel.querySelector('[data-pass-node]'), null);
    panel.innerHTML = app.evaluate(`pausedRunPanelHTML(${JSON.stringify(paused)},{advanced:true})`);
    const advanced = panel.querySelector('.run-advanced-recovery');
    assert.equal(Boolean(advanced?.querySelector('[data-pass-node]')), canPass);
    if (advanced) assert.equal(advanced.open, false);
  }
});

test('technical waits are not approvable and show diagnostics with the correct recovery path', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const run = {
    id: 'run-technical', status:'waiting', workflowId:'flow-1',
    workflowSnapshot:{ id:'flow-1', nodes:[{id:'review',type:'agent',name:'评审节点'}] },
    nodes:{review:{nodeId:'review',status:'waiting_approval',error:'未收到 submit_gate_result，恢复 CLI session 后仍未提交'}},
  };
  app.evaluate(`state.data.runs=[${JSON.stringify(run)}];state.activeRun=state.data.runs[0]`);
  const output = app.document.createElement('div');
  output.innerHTML = app.evaluate(`humanDecisionPanelHTML('run-technical','review',state.activeRun.nodes.review,
    state.activeRun.workflowSnapshot.nodes[0],state.activeRun.workflowSnapshot.nodes,state.activeRun)`);
  assert.match(output.querySelector('.callout-content').textContent, /退出前没有提交可验证的节点结果/);
  assert.doesNotMatch(output.querySelector('.callout-content').textContent, /submit_gate_result/);
  assert.match(output.querySelector('details pre').textContent, /submit_gate_result/);
  assert.equal(output.querySelector('[data-approve]'), null);
  assert.ok(output.querySelector('[data-retry-node="run-technical"]'));
  assert.equal(app.evaluate('approvalSelectable(state.activeRun)'), false);
  await app.evaluate(`approveRun('run-technical','review')`);
  assert.equal(app.router.calls.some(c=>c.path==='/api/runs/run-technical/approve'), false);

  app.evaluate(`Object.assign(state.activeRun.nodes.review,{recoveryState:'retry_decision_required',error:'Worker stopped'});`);
  output.innerHTML = app.evaluate(`humanDecisionPanelHTML('run-technical','review',state.activeRun.nodes.review,
    state.activeRun.workflowSnapshot.nodes[0],state.activeRun.workflowSnapshot.nodes,state.activeRun)`);
  assert.ok(output.querySelector('[data-decline-retry]'));
  assert.equal(output.querySelector('[data-approve]'), null);
  await app.evaluate(`approveRun('run-technical','review')`);
  assert.equal(app.router.calls.some(c=>c.path==='/api/runs/run-technical/approve'), false);

  app.evaluate(`Object.assign(state.activeRun.nodes.review,{recoveryState:'none',error:'Please confirm even if the notes mention max turns'});`);
  assert.equal(app.evaluate('approvalSelectable(state.activeRun)'), true);

  app.evaluate(`state.activeRun.status='failed';state.activeRun.nodes.review={
    nodeId:'review',status:'failed',error:'repository example: origin differs from the frozen clone URL'}`);
  output.innerHTML = app.evaluate('failedResumePanelHTML(state.activeRun)');
  assert.match(output.querySelector('.callout-content').textContent,/原运行重试.*沿用发起时保存的仓库/);
  assert.ok(output.querySelector('[data-run-recovery-new].primary'));
  assert.ok(output.querySelector('[data-retry-node].ghost'));
  assert.match(output.querySelector('details pre').textContent,/origin differs from the frozen clone URL/);
});

test('approval list sends context and removes the approved run after refreshing', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const run = {
    id: 'approval-run', projectId: 'project-1', status: 'waiting', workflowId: 'flow-approval', createdAt: '2026-10-20T10:00:00Z',
    executionContext: { responsibleUserId: 7, projectId: 'project-1' },
    workflowSnapshot: {
      id: 'flow-approval', name: '交付 LOOP', version: 1, revision: 1,
      nodes: [{ id: 'review', name: '验收', type: 'approval', taskPrompt: '确认结果' }], edges: [],
    },
    nodes: { review: { status: 'waiting_approval' } },
  };
  app.router.get('/api/runs/approval-run', run);
  app.router.post('/api/runs/approval-run/approve', { ok: true });
  app.router.get('/api/runs', [{ ...run, status: 'running' }]);
  app.router.get('/api/tasks', []);
  app.router.get('/api/issues', []);
  app.router.post('/api/runs/approval-run/retry', { ...run, status: 'running' });
  app.router.post('/api/runs/approval-run/resume', { ...run, status: 'running' });
  app.router.post('/api/runs/approval-run/pause', { ok: true });
  app.evaluate(`
    state.currentUser={id:7,loginName:'reviewer'};
    state.data.runs=${JSON.stringify([run])};
    state.data.tasks=[];state.data.issues=[];
  `);
  await app.evaluate(`renderApprovals(true)`);
  const card = app.document.querySelector('#approvalList .ap-card');
  assert.match(card.textContent, /交付 LOOP/);
  assert.match(card.textContent, /为什么需要人工确认/);
  const draft = card.querySelector('[data-human-context]');
  draft.value = '验收通过，保留截图';
  draft.focus();
  draft.setSelectionRange(2, 4, 'forward');

  await app.evaluate('renderApprovals(true)');
  const refreshed = app.document.querySelector('#approvalList .ap-card');
  const refreshedDraft = refreshed.querySelector('[data-human-context]');
  assert.equal(refreshedDraft.value, '验收通过，保留截图');
  assert.equal(app.document.activeElement, refreshedDraft);
  assert.equal(refreshedDraft.selectionStart, 2);
  assert.equal(refreshedDraft.selectionEnd, 4);
  refreshed.querySelector('[data-approve]').click();
  await settle(6);
  const call = app.router.calls.find(c => c.path === '/api/runs/approval-run/approve');
  assert.equal(call.method, 'POST');
  assert.equal(call.body.context, '验收通过，保留截图');
  assert.equal(app.document.querySelector('#approvalList .ap-card'), null);
  assert.match(app.document.querySelector('#approvalList').textContent, /没有需要你拍板的需求/);

  app.evaluate(`
    state.data.runs=[${JSON.stringify(run)}];
    state.activeRun=state.data.runs[0];
    const root=document.createElement('div');root.className='human-decision';
    root.innerHTML='<textarea data-human-context>补充测试日志</textarea><button id="retry-source"></button>';
    document.body.append(root);
  `);
  await app.evaluate(`retryWaitingNode('approval-run','review',document.querySelector('#retry-source'))`);
  assert.equal(app.router.calls.find(c => c.path === '/api/runs/approval-run/retry').body.context, '补充测试日志');
  await app.evaluate(`resumePausedRun('approval-run',document.querySelector('#retry-source'))`);
  assert.equal(app.router.calls.find(c => c.path === '/api/runs/approval-run/resume').body.context, '补充测试日志');
  const patched = app.evaluate(`patchCachedRun('approval-run',{pauseRequested:true});state.activeRun.pauseRequested`);
  assert.equal(patched, true);
  app.evaluate(`window.__pauseRun=pauseRun('approval-run')`);
  await settle(2);
  app.document.querySelector('#confirmOkBtn').click();
  await app.evaluate(`window.__pauseRun`);
  assert.ok(app.router.calls.some(c => c.method === 'POST' && c.path === '/api/runs/approval-run/pause'));
});

test('skip reasons keep route labels verbatim while naming upstream nodes', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const texts = app.evaluate(`
    (() => {
      const wf={nodes:[{id:'classify',name:'Classify'},{id:'small',name:'Small branch'},{id:'large',name:'Large branch'},
        {id:'classification',name:'Another node'},{id:'size',name:'Size node'}]};
      const numeric={nodes:[{id:'0',name:'零点节点'},{id:'small',name:'Small branch'}]};
      const punctuation={nodes:[...numeric.nodes,{id:'build；check',name:'Build Check'}]};
      const nestedGraph={nodes:[{id:'a',name:'First'},{id:'b',name:'Second'},{id:'a 已跳过（b',name:'Unrelated'}],
        edges:[{source:'a',target:'join'},{source:'b',target:'a'}]};
      const joinedReason='a 已跳过；b 已跳过';
      const ambiguousRoute='a 路由 [small] 未选择此分支；b 路由 [large] 未选择此分支';
      const joinedGraph={nodes:[...nestedGraph.nodes,{id:'a 已跳过；b',name:'Combined'}],
        edges:[{source:'a',target:'join'},{source:'b',target:'join'},{source:'a 已跳过；b',target:'join'}]};
      const quotedArtifact='a 的产物 p 字段 /x 未匹配条件 "x 未匹配条件 true；b 路由 [y"；c 路由 [z] 未选择此分支';
      const quotedGraph={nodes:[...joinedGraph.nodes,{id:'c',name:'Third'}],
        edges:['a','b','c'].map(source=>({source,target:'join'}))};
      const join={id:'join',name:'Join'};
      return {
        route: skipReasonText({skipReason:'classify 路由 [small] 未选择此分支'},wf,{name:'Large branch'}),
        artifact: skipReasonText({skipReason:'classify 的产物 classification 字段 /size 未匹配条件 "small"'},wf,{name:'Large branch'}),
        plain: skipReasonText({skipReason:'classify 已跳过'},wf,{name:'Large branch'}),
        nested: skipReasonText({skipReason:'small 已跳过（classify 的产物 classification 字段 /size 未匹配条件 "small；large"）；large 已命中其他条件，未选择默认分支'},wf,{name:'Join'}),
        numeric: skipReasonText({skipReason:'0 路由 [small] 未选择此分支'},numeric,{name:'Small branch'}),
        graphNested: skipReasonText({skipReason:'a 已跳过（b 路由 [small] 未选择此分支）'},nestedGraph,join),
        ambiguousJoin: skipReasonText({skipReason:joinedReason},joinedGraph,join),
        ambiguousRoute: skipReasonText({skipReason:ambiguousRoute},joinedGraph,join),
        ambiguousQuotedArtifact: skipReasonText({skipReason:quotedArtifact},quotedGraph,join),
        overlappingMarkers: skipReasonText({skipReason:quotedArtifact.replace('x 未匹配条件 true','x 未匹配条件 未匹配条件 true')},quotedGraph,join),
        uniqueJoin: skipReasonText({skipReason:joinedReason},{...joinedGraph,edges:joinedGraph.edges.slice(0,2)},join),
        uniqueNested: skipReasonText({skipReason:'a 已跳过（b 路由 [small] 未选择此分支）'},
          {...nestedGraph,edges:[...nestedGraph.edges,{source:'a 已跳过（b',target:'join'}]},join),
        punctuationId: skipReasonText({skipReason:'build；check 已跳过'},punctuation,{name:'Join'}),
        punctuationPointer: skipReasonText({skipReason:'build；check 的产物 classification 字段 /field；0 已跳过 未匹配条件 true；0 已跳过'},punctuation,{name:'Join'}),
      };
    })()
  `);
  // The upstream node keeps its display name; the reported route label does not.
  assert.equal(texts.route, '上游Classify 路由 [small] 未选择此分支，因此跳过 Large branch');
  assert.equal(texts.artifact, '上游Classify 的产物 classification 字段 /size 未匹配条件 "small"，因此跳过 Large branch');
  assert.equal(texts.plain, '上游Classify 已跳过，因此跳过 Large branch');
  assert.equal(texts.nested, '上游Small branch 已跳过（Classify 的产物 classification 字段 /size 未匹配条件 "small；large"）；Large branch 已命中其他条件，未选择默认分支，因此跳过 Join');
  // A numeric node id must not corrupt the protected route label.
  assert.equal(texts.numeric, '上游零点节点 路由 [small] 未选择此分支，因此跳过 Small branch');
  assert.equal(texts.graphNested, '上游First 已跳过（Second 路由 [small] 未选择此分支），因此跳过 Join');
  assert.equal(texts.ambiguousJoin, 'a 已跳过；b 已跳过');
  assert.equal(texts.ambiguousRoute, 'a 路由 [small] 未选择此分支；b 路由 [large] 未选择此分支');
  assert.equal(texts.ambiguousQuotedArtifact, 'a 的产物 p 字段 /x 未匹配条件 "x 未匹配条件 true；b 路由 [y"；c 路由 [z] 未选择此分支');
  assert.equal(texts.overlappingMarkers, 'a 的产物 p 字段 /x 未匹配条件 "x 未匹配条件 未匹配条件 true；b 路由 [y"；c 路由 [z] 未选择此分支');
  assert.equal(texts.uniqueJoin, '上游First 已跳过；Second 已跳过，因此跳过 Join');
  assert.equal(texts.uniqueNested, texts.graphNested);
  assert.equal(texts.punctuationId, '上游Build Check 已跳过，因此跳过 Join');
  assert.equal(texts.punctuationPointer, '上游Build Check 的产物 classification 字段 /field；0 已跳过 未匹配条件 true；零点节点 已跳过，因此跳过 Join');
});

// 纯人工门禁节点没有可重跑的执行体，卡片上不该出现点了也没用的重试按钮。
test('a pure approval gate offers no retry button while agent waits still do', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const out = app.evaluate(`(() => {
    const wf={id:'flow-gate',nodes:[
      {id:'build',name:'构建',type:'script'},
      {id:'gate',name:'验收',type:'approval',rejectTo:'build'},
      {id:'agent',name:'评审',type:'agent'}]};
    const run={id:'run-gate-btn',status:'waiting',workflowSnapshot:wf,
      nodes:{build:{status:'succeeded'},gate:{status:'waiting_approval'},agent:{status:'waiting_approval'}}};
    return {
      gate:waitingActionButtons(run.id,'gate',run.nodes.gate,wf.nodes[1],wf.nodes,run),
      agent:waitingActionButtons(run.id,'agent',run.nodes.agent,wf.nodes[2],wf.nodes,run),
    };
  })()`);
  assert.match(out.gate, /data-approve="run-gate-btn"/);
  assert.match(out.gate, /data-reject="run-gate-btn"/);
  assert.doesNotMatch(out.gate, /data-retry-node/);
  assert.match(out.agent, /data-approve="run-gate-btn"/);
  assert.match(out.agent, /data-retry-node="run-gate-btn"/);
  assert.match(out.agent, /补充信息，重跑当前节点/);
});

// 卡片里写的说明就是退回原因：预填它，并且只提交一份，不再包一层「人工补充上下文」。
test('sending a run back prefills the card note and submits a single reason', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  app.router.post('/api/runs/run-reject/reject', { ok: true });
  const run = {
    id: 'run-reject', projectId: 'p1', status: 'waiting', workflowId: 'flow-approval',
    createdAt: '2026-10-20T10:00:00Z',
    executionContext: { responsibleUserId: 7, projectId: 'p1' },
    workflowSnapshot: {
      id: 'flow-approval', name: '交付 LOOP', version: 1, revision: 1,
      nodes: [{ id: 'build', name: '构建', type: 'script' },
        { id: 'review', name: '验收', type: 'approval', rejectTo: 'build' }],
      edges: [{ source: 'build', target: 'review' }],
    },
    nodes: { build: { status: 'succeeded' }, review: { status: 'waiting_approval' } },
  };
  app.evaluate(`
    state.currentUser={id:7,loginName:'reviewer'};
    state.data.projects=[{id:'p1',key:'AF',name:'Alpha',ownerId:7,members:[]}];state.projectFilter='p1';
    state.data.issues=[];state.data.tasks=[];
    state.data.runs=[${JSON.stringify(run)}];
    const host=document.createElement('div');host.className='ap-card';host.dataset.apNoteKey='note';
    host.innerHTML='<textarea data-human-context>缺少性能数据，补齐后再继续</textarea>' +
      '<button id="reject-source" data-target="build" data-target-name="构建"></button>';
    document.body.append(host);
  `);
  const pending = app.evaluate(`rejectRun('run-reject','review',document.querySelector('#reject-source'))`);
  await settle(3);
  const modal = app.document.querySelector('#confirmModal');
  assert.ok(modal.classList.contains('open'), 'reject prompt did not open');
  const input = app.document.querySelector('#confirmPromptInput');
  assert.equal(input.value, '缺少性能数据，补齐后再继续');
  app.document.querySelector('#confirmOkBtn').click();
  await pending;
  await settle(3);
  const call = app.router.calls.find(c => c.path === '/api/runs/run-reject/reject');
  assert.ok(call, 'no reject request was sent');
  assert.deepEqual(call.body, { nodeId: 'review', targetId: 'build', reason: '缺少性能数据，补齐后再继续' });
  assert.doesNotMatch(String(call.body.reason), /人工补充上下文/);
});

test('deliverable links keep one row per slot and name patches after their step', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const html = app.evaluate(`(() => {
    const wf={id:'flow-artifacts',nodes:[
      {id:'build',name:'构建',type:'script'},
      {id:'verify',name:'验证',type:'script'},
      {id:'gate',name:'验收',type:'approval'}],
      edges:[{source:'build',target:'gate'},{source:'verify',target:'gate'}]};
    const run={id:'run-artifacts',status:'waiting',repositories:[{repositoryId:'repo-1',name:'app'}],
      workflowSnapshot:wf,
      nodes:{build:{status:'succeeded'},verify:{status:'succeeded'},gate:{status:'waiting_approval'}},
      artifacts:[
        {id:'patch-old',nodeId:'build',name:'repository-patch',path:'/repo/app.patch',repositoryDir:'app',createdAt:'2026-01-01T00:00:00Z'},
        {id:'patch-new',nodeId:'build',name:'repository-patch',path:'/repo/app.patch',repositoryDir:'app',createdAt:'2026-01-02T00:00:00Z'},
        {id:'report-build',nodeId:'build',name:'report.md',path:'/repo/report.md',createdAt:'2026-01-01T00:00:00Z'},
        {id:'report-verify',nodeId:'verify',name:'report.md',path:'/repo2/report.md',createdAt:'2026-01-01T00:00:00Z'},
      ]};
    return approvalReviewLinksHTML(run,wf.nodes[2]);
  })()`);
  // The rerun replaced the earlier patch for the same (step, repo, path).
  assert.match(html, /data-review-artifact="patch-new"/);
  assert.doesNotMatch(html, /data-review-artifact="patch-old"/);
  // Patches are labelled after the step that produced them, not the raw name.
  assert.match(html, /构建 · 代码补丁/);
  // Two deliverables share a file name, so each keeps its step in front.
  assert.match(html, /构建 · report\.md/);
  assert.match(html, /验证 · report\.md/);
  // Committed code changes stay reachable from the same block.
  assert.match(html, /data-review-diff="run-artifacts"/);
  assert.match(html, /查看已提交的代码变更/);
});

// 「没有澄清结论」对审批者不是信息：确认卡片上只保留真正生效的澄清。
test('approval cards show a clarification only when it really exists', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const out = app.evaluate(`(() => {
    const make = status => ({executionContext:{clarificationInput:{status,revision:'r2'}}});
    return {
      approvalMissing:clarificationEvidenceHTML(make('missing'),'approval'),
      approvalIncluded:clarificationEvidenceHTML(make('included'),'approval'),
      runMissing:clarificationEvidenceHTML(make('missing'),'run'),
      nothing:clarificationEvidenceHTML({executionContext:{}},'approval'),
    };
  })()`);
  assert.equal(out.approvalMissing, '');
  assert.equal(out.nothing, '');
  assert.match(out.approvalIncluded, /本次运行已携带澄清结论/);
  assert.match(out.approvalIncluded, /r2/);
  assert.match(out.runMissing, /本次运行无可用的澄清结论/);
});

test('the flow strip marks done, current, and next steps and skips skipped branches', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const out = app.evaluate(`(() => {
    const wf={id:'flow-strip',nodes:[
      {id:'build',name:'构建',type:'script'},
      {id:'skipped',name:'跳过的分支',type:'agent'},
      {id:'gate',name:'验收',type:'approval',rejectTo:'build'},
      {id:'ship',name:'发布',type:'agent'}],
      edges:[{source:'build',target:'gate'},{source:'skipped',target:'gate'},{source:'gate',target:'ship'}]};
    const run={id:'run-strip',status:'waiting',workflowSnapshot:wf,
      nodes:{build:{status:'succeeded'},skipped:{status:'skipped'},gate:{status:'waiting_approval'}}};
    return {
      html:approvalFlowStripHTML(run,wf.nodes[2]),
      empty:approvalFlowStripHTML({workflowSnapshot:{nodes:[]}},{id:'x',type:'approval'}),
      nonGate:approvalFlowStripHTML(run,wf.nodes[3]),
    };
  })()`);
  assert.doesNotMatch(out.html, /跳过的分支/);
  assert.match(out.html, /class="ap-flow-step is-done"[^>]*>构建</);
  assert.match(out.html, /class="ap-flow-step is-current"[^>]*>验收</);
  assert.match(out.html, /class="ap-flow-step is-next"[^>]*>发布</);
  assert.match(out.html, /class="ap-flow-rework"[^>]*>退回至「构建」/);
  assert.equal(out.empty, '');
  assert.equal(out.nonGate, '');
});

test('the upstream summary quotes what the previous step actually produced', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const out = app.evaluate(`(() => {
    const wf={id:'flow-up',nodes:[
      {id:'build',name:'构建',type:'script'},
      {id:'quiet',name:'静默步骤',type:'script'},
      {id:'gate',name:'验收',type:'approval'}],
      edges:[{source:'build',target:'gate'},{source:'quiet',target:'gate'}]};
    const run={id:'run-up',status:'waiting',workflowSnapshot:wf,nodes:{
      build:{status:'succeeded',gateResult:{summary:'11 个测试全部通过'}},
      quiet:{status:'succeeded',activity:'已完成'},
      gate:{status:'waiting_approval'}}};
    return {
      html:approvalUpstreamSummaryHTML(run,wf.nodes[2]),
      empty:approvalUpstreamSummaryHTML({workflowSnapshot:wf,nodes:{build:{status:'succeeded'},gate:{status:'waiting_approval'}}},wf.nodes[2]),
    };
  })()`);
  assert.match(out.html, /上游执行摘要/);
  assert.match(out.html, /构建<\/b><span[^>]*>11 个测试全部通过/);
  // A step that only says “已完成” adds no information, and neither does an empty block.
  assert.doesNotMatch(out.html, /静默步骤/);
  assert.equal(out.empty, '');
});

test('an issue-linked approval card offers both the run and the requirement', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const run = {
    id: 'run-approval-card', projectId: 'p1', status: 'waiting', workflowId: 'flow-approval',
    createdAt: '2026-10-20T10:00:00Z',
    executionContext: { responsibleUserId: 7, projectId: 'p1' },
    workflowSnapshot: {
      id: 'flow-approval', name: '交付 LOOP', version: 1, revision: 1,
      nodes: [{ id: 'build', name: '构建', type: 'script' },
        { id: 'review', name: '验收', type: 'approval', rejectTo: 'build' }],
      edges: [{ source: 'build', target: 'review' }],
    },
    nodes: { build: { status: 'succeeded' }, review: { status: 'waiting_approval' } },
  };
  const html = app.evaluate(`(() => {
    state.currentUser={id:7,loginName:'reviewer'};
    state.data.projects=[{id:'p1',key:'AF',name:'Alpha',ownerId:7,members:[]}];
    state.data.issues=[{id:'iss-9',projectId:'p1',number:9,source:'github',title:'发布页样式错乱'}];
    state.data.tasks=[{id:'task-9',runId:'run-approval-card',issueId:'iss-9',status:'running'}];
    const run=${JSON.stringify(run)};
    state.data.runs=[run];
    return approvalCardHTML(run);
  })()`);
  const card = app.document.createElement('div');
  card.innerHTML = html;
  const side = card.querySelector('.ap-side');
  assert.ok(side, 'card has no action column');
  assert.equal(side.querySelector('[data-open-logs="run-approval-card"]').textContent.trim(), '查看运行');
  assert.equal(side.querySelector('[data-open-issue="iss-9"]').textContent.trim(), '打开需求');
  assert.match(card.querySelector('.ap-head b').textContent, /发布页样式错乱/);
  assert.match(card.querySelector('.ap-meta').textContent, /AF-9/);
});

test('the view tabs, handled receipts, and cross-project hint drive the list', async (t) => {
  const app = await loadApp();
  t.after(app.close);
  const card = (id, projectId) => ({
    id, projectId, status: 'waiting', workflowId: 'flow-approval', createdAt: '2026-10-20T10:00:00Z',
    executionContext: { responsibleUserId: 7, projectId },
    workflowSnapshot: {
      id: 'flow-approval', name: '交付 LOOP', version: 1, revision: 1,
      nodes: [{ id: 'build', name: '构建', type: 'script' },
        { id: 'review', name: '验收', type: 'approval', rejectTo: 'build' }],
      edges: [{ source: 'build', target: 'review' }],
    },
    nodes: { build: { status: 'succeeded' }, review: { status: 'waiting_approval' } },
  });
  const mine = card('run-mine', 'p1');
  const other = card('run-other', 'p2');
  const done = {
    ...card('run-done', 'p1'), status: 'running',
    nodes: { build: { status: 'succeeded' }, review: { status: 'succeeded' } },
  };
  app.evaluate(`
    state.currentUser={id:7,loginName:'reviewer'};
    state.authRequired=false;
    state.data.projects=[{id:'p1',key:'AF',name:'Alpha',ownerId:7,members:[]},{id:'p2',key:'OP',name:'Other',ownerId:7,members:[]}];
    state.projectFilter='p1';
    state.data.issues=[];state.data.tasks=[];
    state.data.runs=${JSON.stringify([mine, other, done])};
    window.__scopeCalls=0;
    selectProject=()=>{window.__scopeCalls+=1};
    recordApprovalDecision(state.data.runs.find(r=>r.id==='run-done'),'review','approved',{note:'验收通过'});
  `);
  await app.evaluate('renderApprovals(true)');
  const tab = name => app.document.querySelector(`[data-ap-tab="${name}"]`);
  assert.equal(tab('mine').classList.contains('active'), true);
  assert.equal(tab('mine').querySelector('[data-ap-tab-count="mine"]').textContent, '1');
  assert.equal(tab('handled').querySelector('[data-ap-tab-count="handled"]').textContent, '1');
  assert.equal(app.document.querySelectorAll('#approvalList .ap-card').length, 1);
  assert.match(app.document.querySelector('#approvalStats').textContent, /1 条待确认/);

  // The other project is out of scope here, so the toolbar explains how to see it.
  const hint = app.document.querySelector('#approvalScopeHint');
  assert.equal(hint.hidden, false);
  assert.match(hint.textContent, /其他项目还有 1 条待你确认/);
  hint.querySelector('[data-ap-all-projects]').click();
  assert.equal(app.evaluate('window.__scopeCalls'), 1);

  tab('all').click();
  await settle(4);
  assert.equal(tab('all').classList.contains('active'), true);
  assert.equal(tab('mine').classList.contains('active'), false);
  assert.equal(app.document.querySelectorAll('#approvalList .ap-card').length, 1);

  tab('handled').click();
  await settle(4);
  assert.equal(tab('handled').classList.contains('active'), true);
  const handledCard = app.document.querySelector('#approvalList .ap-card.is-handled');
  assert.ok(handledCard, 'the recorded decision did not reach the handled tab');
  assert.match(handledCard.textContent, /已通过/);
  assert.match(handledCard.textContent, /验收通过/);
  assert.equal(handledCard.querySelector('[data-open-logs="run-done"]').textContent.trim(), '查看运行');
  assert.match(app.document.querySelector('#approvalStats').textContent, /1 条已处理记录/);
  assert.equal(app.document.querySelector('#approvalBatch').hidden, true);
});
