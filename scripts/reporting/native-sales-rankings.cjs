'use strict';
// A separate read-only report, not a catalog writer, watcher or lifecycle sender.
const fs=require('node:fs'),path=require('node:path'),{spawnSync}=require('node:child_process'),{createHash}=require('node:crypto');
const SCHEMA='patris.sales-rankings.v1',ZONE='Asia/Tehran',MAX=48,MS=86400000;
const persian=new Intl.DateTimeFormat('en-US-u-ca-persian-nu-latn',{timeZone:ZONE,year:'numeric',month:'2-digit',day:'2-digit'});
const gregorian=new Intl.DateTimeFormat('en-CA-u-ca-gregory-nu-latn',{timeZone:ZONE,year:'numeric',month:'2-digit',day:'2-digit',hour:'2-digit',minute:'2-digit',second:'2-digit',hourCycle:'h23'});
const parts=(fmt,d)=>Object.fromEntries(fmt.formatToParts(d).filter(x=>x.type!=='literal').map(x=>[x.type,Number(x.value)]));
const pad=(n,w=2)=>String(n).padStart(w,'0');
const key=(x)=>pad(x.year,4)+'-'+pad(x.month)+'-'+pad(x.day);
const index=(x)=>Math.floor(Date.UTC(x.year,x.month-1,x.day)/MS);
const solarDay=(i)=>key(parts(persian,new Date(i*MS+12*3600000)));
const todayIndex=(d)=>index(parts(gregorian,d));
function midnight(i){
  const local=new Date(i*MS);let t=i*MS;
  for(let n=0;n<4;n++){const q=parts(gregorian,new Date(t));const wall=Date.UTC(q.year,q.month-1,q.day,q.hour,q.minute,q.second);const delta=i*MS-wall;if(!delta)break;t+=delta;}
  const q=parts(gregorian,new Date(t));
  if(q.year!==local.getUTCFullYear()||q.month!==local.getUTCMonth()+1||q.day!==local.getUTCDate()||q.hour!==0||q.minute!==0||q.second!==0)throw Error('calendar_boundary');
  return new Date(t).toISOString();
}
function nativeDate(raw){const a=String(raw??'').trim().match(/^(\d{2}|\d{4})[./-](\d{1,2})[./-](\d{1,2})$/);if(!a)return null;const y=Number(a[1])+(a[1].length===2?1400:0),m=Number(a[2]),d=Number(a[3]);if(y<1300||y>1600||m<1||m>12||d<1||d>31)return null;const s=pad(y,4)+'-'+pad(m)+'-'+pad(d);try{return solarDay(solarIndex(s))===s?s:null;}catch{return null;}}
const lookup=new Map();
function solarIndex(s){if(lookup.has(s))return lookup.get(s);const y=Number(s.slice(0,4));let lo=Math.floor(Date.UTC(y+620,0,1)/MS),hi=Math.floor(Date.UTC(y+623,0,1)/MS);while(lo<=hi){const mid=Math.floor((lo+hi)/2),d=solarDay(mid);if(d===s){lookup.set(s,mid);return mid;}if(d<s)lo=mid+1;else hi=mid-1;}throw Error('calendar_date');}
const exact=(v)=>String(v??'').trim();
const numID=v=>/^[1-9]\d{0,19}$/.test(exact(v));
const codeOK=v=>/^\d{1,24}$/.test(v)&&/[1-9]/.test(v);
const hash=(v)=>createHash('sha256').update(v).digest('hex');
const digest=p=>hash(fs.readFileSync(p));
// Source is numeric BDE data; shortest decimal JSON representation is promoted
// exactly to a common 15-digit fixed scale. No floating quantity addition.
const scale=10n**15n;
function quantity(v){const s=exact(v),m=s.match(/^(-?)(\d{1,12})(?:\.(\d{1,15}))?$/);if(!m)return null;const n=BigInt(m[2])*scale+BigInt((m[3]||'').padEnd(15,'0'));return m[1]? -n:n;}
function ranges(now,earliest){
  const cur=todayIndex(now),today=solarDay(cur),weekday=new Date(cur*MS).getUTCDay(),week=cur-((weekday+1)%7);
  const month=solarIndex(today.slice(0,8)+'01'),year=solarIndex(today.slice(0,4)+'-01-01');
  return {day:cur,week,month,year,all:earliest?solarIndex(earliest):null};
}
function groupRows(rows,now){
  const groups=new Map(),recnos=new Set(),badDates=new Set();
  const today=solarDay(todayIndex(now));let invalidGlobal=false,earliest=null,latest=null;
  for(const r of rows){
    const rec=exact(r.Recno);if(!numID(rec)||recnos.has(rec))throw Error('native_record_identity');recnos.add(rec);
    const t=exact(r.Noe);if(!['1','-1','14','-14'].includes(t))continue;
    const d=nativeDate(r.Dates),f=exact(r.Sanad_rasmi),factor=exact(r.Factor),account=exact(r.Code_name);
    if(!d){invalidGlobal=true;continue;}
    if(d>today){invalidGlobal=true;continue;}
    if(!numID(f)||!numID(factor)||!numID(account)){badDates.add(d);continue;}
    const kind=t.replace('-',''),k=kind+'\0'+d.slice(0,4)+'\0'+f;
    const g=groups.get(k)??{active:[],retired:[],days:new Set(),kind};
    g.days.add(d);groups.set(k,g);
    const item={d,rec:BigInt(rec),identity:factor+'\0'+d+'\0'+account};
    if(t.startsWith('-')){g.retired.push(item);continue;}
    const code=exact(r.Code_kala),q=quantity(r.Total);
    g.active.push({...item,code,q});
    if(!earliest||d<earliest)earliest=d;if(!latest||d>latest)latest=d;
  }
  const lines=[];let retiredOnly=0,corrected=0,held=0;
  for(const g of groups.values()){
    if(!g.active.length){retiredOnly++;continue;}
    const min=g.active.reduce((a,x)=>x.rec<a?x.rec:a,g.active[0].rec);
    // Retired native records must precede all active replacement rows. A change
    // of account/date between an older retired revision and present active is
    // not by itself a conflict; conflicting simultaneous active rows are held.
    if(new Set(g.active.map(x=>x.identity)).size!==1||g.retired.some(x=>x.rec>=min)||
      g.active.some(x=>!codeOK(x.code)||x.q===null||x.q===0n||(g.kind==='14'&&x.q<=0n))){
      held++;for(const d of g.days)badDates.add(d);continue;
    }
    if(g.retired.length)corrected++;
    for(const a of g.active)lines.push({d:a.d,code:a.code,q:g.kind==='14'?-a.q:a.q});
  }
  return {lines,earliest,latest,badDates,invalidGlobal,diagnostics:{source_rows:rows.length,document_groups:groups.size,retired_only:retiredOnly,corrected_groups:corrected,held_groups:held}};
}
function ranked(rows,now,sourceRevision,{completeHistory=false}={}){
  if(!(now instanceof Date)||isNaN(now))throw Error('observation_clock');
  const g=groupRows(rows,now), bounds=ranges(now,g.earliest),to=now.toISOString(),periods={};
  for(const [name,i] of Object.entries(bounds)){
    if(i===null||g.invalidGlobal||!g.earliest){periods[name]={status:'unavailable',from:null,to,items:[]};continue;}
    const requested=solarDay(i),start=requested<g.earliest?g.earliest:requested;
    const from=midnight(solarIndex(start));
    const affected=[...g.badDates].some(d=>d>=requested);
    let status=affected||requested<g.earliest||(name==='all'&&!completeHistory)?'partial':'ready';
    const totals=new Map();
    for(const a of g.lines)if(a.d>=start)totals.set(a.code,(totals.get(a.code)||0n)+a.q);
    const items=[...totals].filter(([,n])=>n>0n).sort((a,b)=>a[1]===b[1]?(a[0]<b[0]?-1:a[0]>b[0]?1:0):(a[1]>b[1]?-1:1)).slice(0,MAX).map(([product_code],i)=>({product_code,rank:i+1}));
    periods[name]={status,from,to,items};
  }
  return {envelope:{schema:SCHEMA,generated_at:to,source_revision:sourceRevision,timezone:ZONE,periods},diagnostics:{...g.diagnostics,has_held_dates:g.badDates.size>0,invalid_global:g.invalidGlobal}};
}
function verifyLanguage(p){
  const a=fs.readFileSync(p,'latin1').split(/\r?\n/);
  const pins={218:'Sale@Sale@ Sale',219:'Purchase@Purchase@Purchase',220:'Receive Cash@Cash@R@Cash',224:'Opening Credit@Opening Credit@Capital',227:'Discount in Receive@Discount in R@Discount in Sale',231:'Sale Return@Sale R@Sale Return',232:'Purchase Return@Purchase R@Purchase Return',234:'Receive to POS@POS Card@Receive to POS',236:'Order@ Order@ Order'};
  for(const [n,s] of Object.entries(pins))if(a[Number(n)-1]!==s)throw Error('native_type_dictionary');
}
function readSnapshot(opts){
  const {reader,readerSHA,config,source,language,timeoutMs=60000}=opts;
  if(!Number.isInteger(timeoutMs)||timeoutMs<1000||timeoutMs>60000)throw Error('native_read_timeout_bound');
  if(!/^[a-f0-9]{64}$/.test(readerSHA)||digest(reader)!==readerSHA)throw Error('reader_identity');
  const real=fs.realpathSync(source);
  if(process.platform!=='win32'||path.resolve(real).toLowerCase()!==path.resolve('C:/Patris/data4/wraz.db').toLowerCase()||path.resolve(real).toLowerCase()!==path.resolve(source).toLowerCase())throw Error('scope_not_enrolled');
  verifyLanguage(language);
  const before=fs.statSync(real),beforeSHA=digest(real);
  if(!before.isFile()||before.size>16*1024*1024)throw Error('book_bounds');
  const env=Object.fromEntries(Object.entries(process.env).filter(([k])=>!(/^(PATRIS_EXPORT_|DIGITALOGIC_|HTTP_PROXY$|HTTPS_PROXY$|ALL_PROXY$)/i.test(k))));env.NO_COLOR='1';
  const p=spawnSync(reader,['convert',real,'--config',config,'--direct-access=false','--raw','--output=-','--format=json','--watch=false','--send-url=','--send-command=','--send-initial=false'],{env,windowsHide:true,timeout:timeoutMs,maxBuffer:160*1024*1024,encoding:'utf8',stdio:['ignore','pipe','pipe']});
  if(p.error||p.status!==0)throw Error('native_read_failed');
  const rows=JSON.parse(p.stdout),after=fs.statSync(real);
  if(before.mtimeMs!==after.mtimeMs||before.size!==after.size||beforeSHA!==digest(real)||!Array.isArray(rows)||!rows.length||rows.length>200000)throw Error('coherent_book_required');
  if(!['Recno','Noe','Dates','Code_name','Code_kala','Total','Factor','Sanad_rasmi'].every(k=>Object.hasOwn(rows[0],k)))throw Error('native_schema');
  const rev='sha256:'+hash(SCHEMA+'\0active-data4\0'+beforeSHA);
  return ranked(rows,new Date(),rev);
}
function main(){const args=process.argv.slice(2);if(args.length!==10||args.some((v,i)=>i%2===0&&!['--reader','--reader-sha256','--config','--source','--language'].includes(v)))throw Error('arguments');const x=Object.fromEntries(Array.from({length:5},(_,i)=>[args[2*i],args[2*i+1]]));if(Object.keys(x).length!==5)throw Error('arguments');const r=readSnapshot({reader:x['--reader'],readerSHA:x['--reader-sha256'],config:x['--config'],source:x['--source'],language:x['--language']});process.stdout.write(JSON.stringify(r.envelope)+'\n');}
if(require.main===module){try{main();}catch(e){const safe=['arguments','reader_identity','scope_not_enrolled','native_type_dictionary','book_bounds','native_read_failed','coherent_book_required','native_schema','native_record_identity','calendar_boundary'];console.error(JSON.stringify({error:safe.includes(e.message)?e.message:'rankings_unavailable'}));process.exitCode=1;}}
module.exports={ranked,nativeDate,ranges,midnight,readSnapshot,verifyLanguage};
