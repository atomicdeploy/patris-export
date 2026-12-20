'use strict';
// A single fresh rank-only request. No scheduler install, SSH setup, credential
// access, persistent queue, legacy commerce hook, replay, or implicit retry.
const fs=require('node:fs'),path=require('node:path');
const {spawnSync}=require('node:child_process');
const {createHash,randomBytes}=require('node:crypto');
const {performance}=require('node:perf_hooks');
const {readSnapshot}=require('./native-sales-rankings.cjs');

const SCHEMA='patris.sales-rankings.v1',ZONE='Asia/Tehran';
const KEYS=['day','week','month','year','all'];
const MAX_AGE_MS=180000,FUTURE_SKEW_MS=5000,CYCLE_MS=115000,PROFILE_MS=5000,PREFLIGHT_MS=12000,READ_MS=60000,SSH_MS=25000;
const SSH_EXE='C:\\Windows\\System32\\OpenSSH\\ssh.exe';
const REMOTE_COMMAND='/usr/bin/php /opt/digitalogic/home-rankings/ops/home-rankings/receive-sales.php';
const RECEIVER='/opt/digitalogic/home-rankings/ops/home-rankings/receive-sales.php',DESTINATION='/var/lib/digitalogic/home-rankings';
const RECEIVER_SHA='2a6c4907f0bc0e2386b68b68d658ceb6e01265e378c7cc6e000ebf4e5e67fd9e';
const CHECK_COMMAND="/usr/bin/sha256sum -- "+RECEIVER+" && /usr/bin/stat -c '%u:%g:%a' -- "+RECEIVER+" "+DESTINATION;
const SSH_BASE=Object.freeze(['-T','-o','BatchMode=yes','-o','ConnectTimeout=6','-o','ServerAliveInterval=4','-o','ServerAliveCountMax=2','-o','StrictHostKeyChecking=accept-new','root@office.digitalogic.ir']);
const SSH_ARGS=Object.freeze([...SSH_BASE,REMOTE_COMMAND]);
const HEX=/^[0-9a-f]{64}$/;
const SHA=v=>createHash('sha256').update(v).digest('hex');
const isObject=v=>v!==null&&typeof v==='object'&&!Array.isArray(v)&&Object.getPrototypeOf(v)===Object.prototype;
const exactKeys=(v,k)=>isObject(v)&&Object.keys(v).length===k.length&&k.every(x=>Object.hasOwn(v,x));
const fail=code=>{throw new Error(code);};

function utcMillis(v){
  if(typeof v!=='string')return NaN;
  const m=v.match(/^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,3}))?Z$/);
  if(!m)return NaN;
  const normalized=m[1]+'.'+(m[2]||'').padEnd(3,'0')+'Z';
  const n=Date.parse(normalized);
  return Number.isFinite(n)&&new Date(n).toISOString()===normalized?n:NaN;
}
function validateEnvelope(e,now){
  if(!exactKeys(e,['schema','generated_at','source_revision','timezone','periods'])||
     e.schema!==SCHEMA||e.timezone!==ZONE||typeof e.source_revision!=='string'||
     !/^sha256:[0-9a-f]{64}$/.test(e.source_revision)||!exactKeys(e.periods,KEYS))fail('snapshot_schema');
  const g=utcMillis(e.generated_at),observed=now instanceof Date?now.getTime():NaN;
  if(!Number.isFinite(observed)||!Number.isFinite(g)||g>observed+FUTURE_SKEW_MS||observed-g>=MAX_AGE_MS)fail('snapshot_clock');
  let unavailable=false;
  for(const name of KEYS){
    const p=e.periods[name];
    if(!exactKeys(p,['status','from','to','items'])||!['ready','partial','unavailable'].includes(p.status)||
       p.to!==e.generated_at||!Array.isArray(p.items)||p.items.length>48)fail('snapshot_period');
    if(p.status==='unavailable'){
      if(p.items.length!==0||p.from!==null)fail('snapshot_period');
      unavailable=true;continue;
    }
    const from=utcMillis(p.from);
    if(!Number.isFinite(from)||from>=g)fail('snapshot_period');
    const seen=new Set();
    for(let i=0;i<p.items.length;i++){
      const row=p.items[i];
      if(!exactKeys(row,['product_code','rank'])||typeof row.product_code!=='string'||
         !/^\d{1,24}$/.test(row.product_code)||!/[1-9]/.test(row.product_code)||
         row.rank!==i+1||seen.has(row.product_code))fail('snapshot_rank');
      seen.add(row.product_code);
    }
  }
  if(unavailable)fail('snapshot_unavailable');
  return e;
}
function nativeSshEnv(env){
  // Pass only ordinary execution/identity-discovery paths. In particular,
  // don't inherit application key, bearer, WordPress or Patris variables.
  const allowed=new Set(['systemroot','windir','path','userprofile','homedrive','homepath','localappdata','appdata','temp','tmp','comspec','username','userdomain','programfiles','programdata','ssh_auth_sock']);
  return Object.fromEntries(Object.entries(env).filter(([k])=>allowed.has(k.toLowerCase())));
}
function sshOnce(bytes,timeout,spawn=spawnSync,env=process.env){
  if(!Number.isInteger(timeout)||timeout<1||timeout>SSH_MS)fail('transport_budget');
  // OpenSSH receives one constant remote command and the opaque JSON only
  // on stdin. No data/path interpolation, no shell, and no retry.
  return spawn(SSH_EXE,[...SSH_ARGS],{input:bytes,stdio:['pipe','pipe','pipe'],shell:false,
    windowsHide:true,timeout,killSignal:'SIGKILL',maxBuffer:8192,env:nativeSshEnv(env)});
}
function checkedOutput(p){
  if(!p||p.error||p.signal||p.status!==0)fail('receiver_identity_unverified');
  const b=Buffer.isBuffer(p.stdout)?p.stdout:Buffer.from(typeof p.stdout==='string'?p.stdout:'','utf8');
  if(b.length>16384)fail('receiver_identity_unverified');
  const s=b.toString('utf8');if(!Buffer.from(s,'utf8').equals(b))fail('receiver_identity_unverified');
  return s;
}
function checkProfile(timeout,spawn=spawnSync,env=process.env){
  const p=spawn(SSH_EXE,['-G',...SSH_BASE],{stdio:['ignore','pipe','pipe'],shell:false,windowsHide:true,timeout,killSignal:'SIGKILL',maxBuffer:16384,env:nativeSshEnv(env)});
  const lines=checkedOutput(p).split(/\r?\n/);
  for(const [k,value] of [['hostname','office.digitalogic.ir'],['port','22'],['user','root']]){
    const matches=lines.filter(x=>x.startsWith(k+' '));
    if(matches.length!==1||matches[0]!==k+' '+value)fail('receiver_identity_unverified');
  }
  return true;
}
function checkReceiver(timeout,spawn=spawnSync,env=process.env){
  // Fixed, read-only command on the same host; no source bytes or stdin.
  const p=spawn(SSH_EXE,[...SSH_BASE,CHECK_COMMAND],{stdio:['ignore','pipe','pipe'],shell:false,windowsHide:true,timeout,killSignal:'SIGKILL',maxBuffer:4096,env:nativeSshEnv(env)});
  if(checkedOutput(p)!==RECEIVER_SHA+'  '+RECEIVER+'\n0:0:644\n0:33:750\n')fail('receiver_identity_unverified');
  return true;
}
function parseReceipt(p,bytes,generatedAt){
  // On nonzero/timeout/unknown stdout, custody is unconfirmed. Never echo
  // raw stdout/stderr (even on failure) and never re-send the same frame.
  if(!p||p.error||p.signal||p.status!==0)fail('transport_unconfirmed');
  const raw=Buffer.isBuffer(p.stdout)?p.stdout:Buffer.from(typeof p.stdout==='string'?p.stdout:'','utf8');
  if(raw.length<2||raw.length>4096)fail('receipt_invalid');
  const text=raw.toString('utf8');
  if(!Buffer.from(text,'utf8').equals(raw)||!/^[^\r\n]+\n$/.test(text))fail('receipt_invalid');
  const keys=[...text.matchAll(/"(state|generated_at|sha256|stdin_sha256)"\s*:/g)].map(m=>m[1]);
  if(keys.length!==4||new Set(keys).size!==4)fail('receipt_invalid');
  let r;try{r=JSON.parse(text);}catch{fail('receipt_invalid');}
  if(!exactKeys(r,['state','generated_at','sha256','stdin_sha256'])||
     r.state!=='published'||r.generated_at!==generatedAt||
     typeof r.sha256!=='string'||!HEX.test(r.sha256)||
     typeof r.stdin_sha256!=='string'||!HEX.test(r.stdin_sha256)||
     r.stdin_sha256!==SHA(bytes))fail('receipt_invalid');
  // Canonical persisted SHA can differ from our exact stdin due to receiver
  // canonicalization. The separate exact stdin digest authenticates this
  // request; no guessed equality with the receiver storage representation.
  return {state:r.state,generated_at:r.generated_at,sha256:r.sha256,stdin_sha256:r.stdin_sha256};
}
function runCycle(opts,deps={}){
  const read=deps.read||readSnapshot, send=deps.send||sshOnce;
  const profile=deps.profile||checkProfile,preflight=deps.preflight||checkReceiver,trace=deps.trace||(()=>{});
  const clock=deps.clock||(()=>new Date()),tick=deps.tick||(()=>performance.now());
  const start=tick();
  const remaining=()=>Math.floor(CYCLE_MS-(tick()-start));
  if(!Number.isFinite(start))fail('cycle_budget');
  const mark=stage=>trace(stage,Math.max(0,Math.floor(tick()-start)));
  const budget=max=>{const t=Math.min(max,remaining());if(!Number.isInteger(t)||t<1000)fail('cycle_budget');return t;};
  mark('profile');
  try{if(profile(budget(PROFILE_MS))!==true)fail('receiver_identity_unverified');}catch(e){if(e.message==='cycle_budget')throw e;fail('receiver_identity_unverified');}
  mark('receiver_preflight');
  try{if(preflight(budget(PREFLIGHT_MS))!==true)fail('receiver_identity_unverified');}catch(e){if(e.message==='cycle_budget')throw e;fail('receiver_identity_unverified');}
  mark('native_read');
  let source;
  try{source=read({...opts,timeoutMs:budget(READ_MS)});}catch(e){if(e.message==='cycle_budget')throw e;fail('source_unavailable');}
  if(remaining()<1)fail('cycle_budget');
  mark('snapshot_validate');
  const e=validateEnvelope(source?.envelope,clock());
  const bytes=Buffer.from(JSON.stringify(e)+'\n','utf8');
  if(bytes.length>65536)fail('snapshot_size');
  mark('transport');
  const timeout=budget(SSH_MS);
  let p;try{p=send(bytes,timeout);}catch{fail('transport_unconfirmed');}
  mark('receipt_check');
  return parseReceipt(p,bytes,e.generated_at);
}
function withLock(dir,action){
  const root=fs.realpathSync(dir);
  if(!fs.statSync(root).isDirectory()||path.resolve(root).toLowerCase()!==path.resolve(dir).toLowerCase())fail('lock_directory');
  const file=path.join(root,'dispatch.lock');
  const marker=JSON.stringify({pid:process.pid,nonce:randomBytes(16).toString('hex')})+'\n';
  let fd;
  try{fd=fs.openSync(file,'wx',0o600);}
  catch(e){if(e.code==='EEXIST')fail('lock_busy');throw e;}
  let written=false;
  try{
    fs.writeFileSync(fd,marker,{encoding:'utf8'});fs.fsyncSync(fd);written=true;
    return action();
  }finally{
    fs.closeSync(fd);
    // Keep an incomplete/foreign reservation for owner reconciliation. Do
    // not auto-remove an unknown previous lock or ever dispatch over it.
    if(written)try{const s=fs.lstatSync(file);if(s.isFile()&&!s.isSymbolicLink()&&fs.readFileSync(file,'utf8')===marker)fs.unlinkSync(file);}catch{/* conservative fail closed on next run */}
  }
}
function retainReceipt(dir,receipt){
  if(!exactKeys(receipt,['state','generated_at','sha256','stdin_sha256'])||
     receipt.state!=='published'||!Number.isFinite(utcMillis(receipt.generated_at))||
     typeof receipt.sha256!=='string'||!HEX.test(receipt.sha256)||
     typeof receipt.stdin_sha256!=='string'||!HEX.test(receipt.stdin_sha256))fail('receipt_invalid');
  const file=path.join(dir,'last-published.json');
  const tmp=path.join(dir,'.published-'+randomBytes(16).toString('hex')+'.tmp');
  let fd,created=false;
  try{
    if(fs.existsSync(file)){
      const st=fs.lstatSync(file);if(!st.isFile()||st.isSymbolicLink()||st.size>4096)fail('local_receipt_unconfirmed');
      const previous=JSON.parse(fs.readFileSync(file,'utf8'));
      if(!exactKeys(previous,['state','generated_at','sha256','stdin_sha256'])||
         previous.state!=='published'||!Number.isFinite(utcMillis(previous.generated_at))||
         typeof previous.sha256!=='string'||typeof previous.stdin_sha256!=='string'||!HEX.test(previous.sha256)||!HEX.test(previous.stdin_sha256)||
         utcMillis(previous.generated_at)>=utcMillis(receipt.generated_at))fail('local_receipt_unconfirmed');
    }
    fd=fs.openSync(tmp,'wx',0o600);
    created=true;
    fs.writeFileSync(fd,JSON.stringify(receipt)+'\n',{encoding:'utf8'});fs.fsyncSync(fd);
    fs.closeSync(fd);fd=undefined;
    fs.renameSync(tmp,file);
  }catch{
    if(fd!==undefined)try{fs.closeSync(fd);}catch{}
    if(created)try{if(fs.lstatSync(tmp).isFile()&&!fs.lstatSync(tmp).isSymbolicLink())fs.unlinkSync(tmp);}catch{}
    // This could happen *after* Office committed. Do not retry the frame.
    fail('local_receipt_unconfirmed');
  }
}
const STAGES=new Set(['start','profile','receiver_preflight','native_read','snapshot_validate','transport','receipt_check','local_receipt','complete']);
function retainAttempt(dir,state,stage,started,elapsed,error=null){
  if(!['running','failed','published'].includes(state)||!STAGES.has(stage)||!Number.isFinite(utcMillis(started))||
     !Number.isInteger(elapsed)||elapsed<0||(error!==null&&!SAFE.has(error)))fail('local_attempt_unconfirmed');
  const file=path.join(dir,'last-attempt.json'),tmp=path.join(dir,'.attempt-'+randomBytes(16).toString('hex')+'.tmp');
  const record={schema:'patris.sales-rankings-attempt.v1',state,stage,started_at:started,updated_at:new Date().toISOString(),elapsed_ms:elapsed,error};
  let fd,created=false;
  try{
    if(fs.existsSync(file)){const st=fs.lstatSync(file);if(!st.isFile()||st.isSymbolicLink()||st.size>4096)fail('local_attempt_unconfirmed');}
    fd=fs.openSync(tmp,'wx',0o600);created=true;
    fs.writeFileSync(fd,JSON.stringify(record)+'\n',{encoding:'utf8'});fs.fsyncSync(fd);
    fs.closeSync(fd);fd=undefined;fs.renameSync(tmp,file);
  }catch{
    if(fd!==undefined)try{fs.closeSync(fd);}catch{}
    if(created)try{if(fs.lstatSync(tmp).isFile()&&!fs.lstatSync(tmp).isSymbolicLink())fs.unlinkSync(tmp);}catch{}
    fail('local_attempt_unconfirmed');
  }
}
function parseArgs(args){
  if(args[0]!=='--execute'||args.length!==11)fail('arguments');
  const names=['--reader','--reader-sha256','--config','--source','--language'];
  const x={};for(let i=1;i<args.length;i+=2){
    if(!names.includes(args[i])||Object.hasOwn(x,args[i])||typeof args[i+1]!=='string'||!args[i+1])fail('arguments');
    x[args[i]]=args[i+1];
  }
  if(Object.keys(x).length!==5||!HEX.test(x['--reader-sha256']))fail('arguments');
  return {reader:x['--reader'],readerSHA:x['--reader-sha256'],config:x['--config'],source:x['--source'],language:x['--language']};
}
function main(){
  const opts=parseArgs(process.argv.slice(2)); // explicit --execute is mandatory
  if(process.platform!=='win32'||!/^([a-z]:\\)/i.test(process.env.LOCALAPPDATA||''))fail('execution_context');
  const dir=path.join(process.env.LOCALAPPDATA,'AtomicDeploy','PatrisExport','home-rankings');
  const receipt=withLock(dir,()=>{
    const started=new Date().toISOString(),tick=performance.now();let stage='start';
    const elapsed=()=>Math.max(0,Math.floor(performance.now()-tick));
    const trace=s=>{stage=s;retainAttempt(dir,'running',stage,started,elapsed());};
    try{
      trace('start');const published=runCycle(opts,{trace});
      trace('local_receipt');retainReceipt(dir,published);stage='complete';
      retainAttempt(dir,'published',stage,started,elapsed());return published;
    }catch(e){
      try{retainAttempt(dir,'failed',stage,started,elapsed(),SAFE.has(e.message)?e.message:'dispatch_unavailable');}catch{}
      throw e;
    }
  });
  process.stdout.write(JSON.stringify(receipt)+'\n');
}
const SAFE=new Set(['arguments','execution_context','lock_directory','lock_busy','cycle_budget','receiver_identity_unverified','source_unavailable','snapshot_schema','snapshot_clock','snapshot_period','snapshot_rank','snapshot_unavailable','snapshot_size','transport_budget','transport_unconfirmed','receipt_invalid','local_receipt_unconfirmed','local_attempt_unconfirmed','dispatch_unavailable']);
if(require.main===module)try{main();}catch(e){console.error(JSON.stringify({error:SAFE.has(e.message)?e.message:'dispatch_unavailable'}));process.exitCode=1;}
module.exports={validateEnvelope,sshOnce,checkProfile,checkReceiver,parseReceipt,runCycle,withLock,retainReceipt,retainAttempt,parseArgs,utcMillis,SSH_EXE,SSH_ARGS,SSH_BASE,REMOTE_COMMAND,CHECK_COMMAND};
