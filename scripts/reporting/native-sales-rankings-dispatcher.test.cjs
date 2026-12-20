'use strict';
const test=require('node:test'),assert=require('node:assert/strict');
const fs=require('node:fs'),os=require('node:os'),path=require('node:path');
const {createHash}=require('node:crypto');
const {validateEnvelope,sshOnce,checkProfile,checkReceiver,parseReceipt,runCycle,withLock,retainReceipt,retainAttempt,parseArgs,utcMillis,SSH_EXE,SSH_ARGS,SSH_BASE,REMOTE_COMMAND,CHECK_COMMAND}=require('./native-sales-rankings-dispatcher.cjs');
const date='2026-12-19T23:28:12.868Z',now=new Date('2026-12-19T23:28:13.000Z');
const hash=b=>createHash('sha256').update(b).digest('hex');
const from='2026-12-19T20:30:00.000Z';
const period=(status='ready',items=[])=>({status,from,to:date,items});
const env=()=>({schema:'patris.sales-rankings.v1',generated_at:date,source_revision:'sha256:'+'1'.repeat(64),timezone:'Asia/Tehran',periods:{day:period(),week:period('ready',[{product_code:'0123',rank:1}]),month:period(),year:period('partial'),all:period('partial')}});
const good=(b,extras={})=>({status:0,signal:null,stdout:Buffer.from(JSON.stringify({state:'published',generated_at:date,sha256:'a'.repeat(64),stdin_sha256:hash(b),...extras})+'\n')});
const opts={reader:'placeholder'};
const deps=(read,send,clock=()=>now,tick=()=>0)=>({read,send,clock,tick,profile:()=>true,preflight:()=>true});
test('fixed one-shot argv, exact LF bytes, privacy and verified receipt; no shell or retry',()=>{
 let calls=0;
 const source=env();
 const r=runCycle(opts,deps(o=>{assert.equal(o.timeoutMs,60000);return {envelope:source,diagnostics:{name:'PRIVATE'}};},(bytes,t)=>{
   calls++;assert.equal(t,25000);
   assert.equal(bytes.toString(),JSON.stringify(source)+'\n');
   assert.ok(!bytes.toString().includes('PRIVATE'));
   return sshOnce(bytes,t,(exe,args,options)=>{
     assert.equal(exe,SSH_EXE);assert.deepEqual(args,SSH_ARGS);
     assert.equal(args.at(-1),REMOTE_COMMAND);
     assert.equal(args.at(-2),'root@office.digitalogic.ir');assert.ok(!args.includes('-p'));
     assert.equal(options.shell,false);assert.equal(options.windowsHide,true);assert.equal(options.timeout,25000);
     assert.equal(options.killSignal,'SIGKILL');assert.deepEqual(options.stdio,['pipe','pipe','pipe']);
     assert.equal(options.env.USERPROFILE,'x');assert.ok(!('DIGITALOGIC_PRODUCT_SYNC_SECRET'in options.env));
     assert.deepEqual(options.input,bytes);return good(options.input);
   },{USERPROFILE:'x',DIGITALOGIC_PRODUCT_SYNC_SECRET:'PRIVATE',PATRIS_EXPORT_RECENT_SALES_TOKEN:'PRIVATE'});
 }));
 assert.equal(calls,1);
 assert.deepEqual(r,{state:'published',generated_at:date,sha256:'a'.repeat(64),stdin_sha256:hash(Buffer.from(JSON.stringify(source)+'\n'))});
});
test('reject accidental execute, stale, future, impossible date, invalid periods, duplicate ranks and unknown keys without transport',()=>{
 assert.throws(()=>parseArgs([]),/arguments/);
 assert.equal(utcMillis('2026-02-31T12:00:00Z').toString(),'NaN');
 const normal=env();
 assert.throws(()=>validateEnvelope(normal,new Date('2026-12-19T23:31:12.868Z')),/snapshot_clock/);
 assert.throws(()=>validateEnvelope(normal,new Date('2026-12-19T23:28:00Z')),/snapshot_clock/);
 const cases=[];
 for(const mutate of [
  e=>e.secret='PRIVATE',e=>e.periods.weeks=period(),
  e=>e.periods.day.to='2026-12-19T23:28:00Z',
  e=>e.periods.day.from='2026-12-20T20:30:00Z',
  e=>e.periods.day.items=[{product_code:'42',rank:2}],
  e=>e.periods.day.items=[{product_code:'42',rank:1},{product_code:'42',rank:2}],
  e=>e.periods.day.items=[{product_code:'000',rank:1}],
  e=>e.periods.day.items=[{product_code:42,rank:1}],
  e=>e.periods.day.items=[{product_code:'42',rank:1,quantity:99}],
  e=>e.periods.day.items=Array.from({length:49},(_,i)=>({product_code:String(i+1),rank:i+1})),
  e=>e.periods.day={status:'unavailable',from:null,to:date,items:[]}
 ]){const e=env();mutate(e);cases.push(e);}
 let calls=0;for(const e of cases)assert.throws(()=>runCycle(opts,deps(()=>({envelope:e}),()=>{calls++;})),/snapshot_/);
 assert.equal(calls,0);
 assert.doesNotThrow(()=>validateEnvelope(normal,now));
});
test('all receipt errors fail closed, exact digest/time, duplicate keys, no line, extra line, nonzero and unknown',()=>{
 const bytes=Buffer.from(JSON.stringify(env())+'\n'),r=good(bytes);
 assert.doesNotThrow(()=>parseReceipt(r,bytes,date));
 for(const response of [
  good(bytes,{state:'duplicate'}),good(bytes,{generated_at:'2026-12-19T23:28:11.868Z'}),
  good(bytes,{stdin_sha256:'2'.repeat(64)}),good(bytes,{sha256:'sha256:'+'a'.repeat(64)}),
  good(bytes,{extra:'PRIVATE'}),good(bytes,{sha256:'A'.repeat(64)}),
  {...r,status:1},{...r,error:new Error('PRIVATE')},{...r,signal:'SIGKILL'},
  {...r,stdout:Buffer.concat([r.stdout,Buffer.from('PRIVATE\n')])},
  {...r,stdout:Buffer.from(r.stdout.toString().trim())},
  {...r,stdout:Buffer.from(r.stdout.toString().replace('{','{"state":"published",'))},
 ])assert.throws(()=>parseReceipt(response,bytes,date),/receipt_invalid|transport_unconfirmed/);
 assert.throws(()=>parseReceipt(r,Buffer.concat([bytes,Buffer.from('\n')]),date),/receipt_invalid/);
});
test('bounded budget and transport failures perform at most one independent send, never reuse failed bytes',()=>{
 let elapsed=0,calls=0;
 assert.throws(()=>runCycle(opts,deps(()=>{throw Error('PRIVATE');},()=>{calls++;})),/source_unavailable/);
 assert.equal(calls,0);
 assert.throws(()=>runCycle(opts,deps(()=>{elapsed=115000;return {envelope:env()};},()=>{calls++;},()=>now,()=>elapsed)),/cycle_budget/);
 assert.equal(calls,0);
 elapsed=0;
 assert.throws(()=>runCycle(opts,deps(()=>{elapsed=106000;return {envelope:env()};},(_,timeout)=>{calls++;assert.equal(timeout,9000);return {status:255};},()=>now,()=>elapsed)),/transport_unconfirmed/);
 assert.equal(calls,1);
});
test('receiver identity gate before any native source bytes: profile and installed role/hash exact, no input on check',()=>{
 const goodProfile='user root\nhostname office.digitalogic.ir\nport 22\n';
 const goodReceiver='2a6c4907f0bc0e2386b68b68d658ceb6e01265e378c7cc6e000ebf4e5e67fd9e  /opt/digitalogic/home-rankings/ops/home-rankings/receive-sales.php\n0:0:644\n0:33:750\n';
 const mocked=(expected,result)=>(exe,args,o)=>{
   assert.equal(exe,SSH_EXE);assert.deepEqual(args,expected);assert.deepEqual(o.stdio,['ignore','pipe','pipe']);assert.ok(!Object.hasOwn(o,'input'));return {status:0,stdout:Buffer.from(result)};
 };
 assert.equal(checkProfile(5000,mocked(['-G',...SSH_BASE],goodProfile)),true);
 assert.equal(checkReceiver(12000,mocked([...SSH_BASE,CHECK_COMMAND],goodReceiver)),true);
 for(const wrong of [goodProfile.replace('office.digitalogic.ir','office.yektayar.ir'),goodProfile.replace('port 22','port 8022'),goodProfile+'port 22\n'])
   assert.throws(()=>checkProfile(5000,mocked(['-G',...SSH_BASE],wrong)),/receiver_identity_unverified/);
 for(const wrong of [goodReceiver.replace('2a6c','ffff'),goodReceiver.replace('0:0:644','0:33:644'),goodReceiver.replace('0:33:750','0:33:777'),'',goodReceiver+'extra\n'])
   assert.throws(()=>checkReceiver(12000,mocked([...SSH_BASE,CHECK_COMMAND],wrong)),/receiver_identity_unverified/);
 let read=0,send=0;
 const d=deps(()=>{read++;return {envelope:env()};},()=>{send++;});
 for(const override of [{profile:()=>false},{preflight:()=>false},{preflight:()=>{throw Error('missing');}}])
   assert.throws(()=>runCycle(opts,{...d,...override}),/receiver_identity_unverified/);
 assert.equal(read,0);assert.equal(send,0);
});
test('local attempt record contains only bounded phase metadata, no data or raw exception',()=>{
 const root=fs.mkdtempSync(path.join(os.tmpdir(),'patris-sales-attempt-test-'));
 const file=path.join(root,'last-attempt.json');
 try{
   retainAttempt(root,'running','receiver_preflight',date,17);
   let j=JSON.parse(fs.readFileSync(file,'utf8'));assert.equal(j.stage,'receiver_preflight');assert.equal(j.elapsed_ms,17);assert.equal(j.error,null);
   assert.throws(()=>retainAttempt(root,'failed','transport',date,5,'PRIVATE'),/local_attempt_unconfirmed/);
   retainAttempt(root,'failed','transport',date,90,'transport_unconfirmed');
   j=JSON.parse(fs.readFileSync(file,'utf8'));assert.deepEqual(Object.keys(j).sort(),['elapsed_ms','error','schema','stage','started_at','state','updated_at']);assert.equal(j.error,'transport_unconfirmed');
 }finally{if(fs.existsSync(file))fs.unlinkSync(file);fs.rmdirSync(root);}
});
test('exclusive owner lock refuses overlap and foreign/stale lock; cleans exact own reservation',()=>{
 const root=fs.mkdtempSync(path.join(os.tmpdir(),'patris-sales-dispatch-test-'));
 try{
   assert.equal(withLock(root,()=>{assert.throws(()=>withLock(root,()=>assert.fail('second writer')),/lock_busy/);return 123;}),123);
   assert.equal(fs.existsSync(path.join(root,'dispatch.lock')),false);
   assert.throws(()=>withLock(root,()=>{throw Error('test failure');}),/test failure/);
   assert.equal(fs.existsSync(path.join(root,'dispatch.lock')),false);
   fs.writeFileSync(path.join(root,'dispatch.lock'),'foreign-stale');
   assert.throws(()=>withLock(root,()=>assert.fail('unexpected action')),/lock_busy/);
   assert.equal(fs.readFileSync(path.join(root,'dispatch.lock'),'utf8'),'foreign-stale');
 }finally{
   const expected=path.join(root,'dispatch.lock');
   if(fs.existsSync(expected))fs.unlinkSync(expected);
   fs.rmdirSync(root);
 }
});
test('only exact receipt metadata is retained and previous local receipt remains after rejection',()=>{
 const root=fs.mkdtempSync(path.join(os.tmpdir(),'patris-sales-receipt-test-'));
 const file=path.join(root,'last-published.json');
 try{
   const bytes=Buffer.from(JSON.stringify(env())+'\n');
   const first=parseReceipt(good(bytes),bytes,date);
   withLock(root,()=>retainReceipt(root,first));
   const saved=fs.readFileSync(file,'utf8');
   assert.deepEqual(JSON.parse(saved),first);assert.ok(!saved.includes('product_code'));
   assert.throws(()=>withLock(root,()=>retainReceipt(root,first)),/local_receipt_unconfirmed/);
   assert.throws(()=>retainReceipt(root,{...first,quantity:8}),/receipt_invalid/);
   assert.equal(fs.readFileSync(file,'utf8'),saved);
   const next={...first,generated_at:'2026-12-19T23:29:12.868Z'};
   withLock(root,()=>retainReceipt(root,next));
   assert.deepEqual(JSON.parse(fs.readFileSync(file,'utf8')),next);
   assert.deepEqual(fs.readdirSync(root),['last-published.json']);
 }finally{
   if(fs.existsSync(file))fs.unlinkSync(file);
   fs.rmdirSync(root);
 }
});
