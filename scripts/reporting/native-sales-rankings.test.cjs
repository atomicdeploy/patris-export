'use strict';
const test=require('node:test'),assert=require('node:assert/strict');
const {ranked,nativeDate,ranges,midnight}=require('./native-sales-rankings.cjs');
const now=new Date('2026-12-20T08:30:00Z');
const line=(rec,kind,day,formal,code,q,opts={})=>({Recno:rec,Noe:kind,Dates:day,Sanad_rasmi:formal,Factor:opts.factor??formal,Code_name:opts.account??'777',Code_kala:code,Total:q,Sharh:'PRIVATE',Tedad:123456,User:'PRIVATE'});
const ids=(x,k)=>x.envelope.periods[k].items.map(y=>y.product_code);
test('Persian Tehran boundaries, Saturday and exclusive observation',()=>{
 assert.equal(nativeDate('05.09.29'),'1405-09-29');
 assert.equal(nativeDate('05.07.31'),null);
 const b=ranges(now,'1404-09-12');
 assert.equal(midnight(b.day),'2026-12-19T20:30:00.000Z');
 assert.equal(midnight(b.week),'2026-12-18T20:30:00.000Z');
 assert.equal(midnight(b.month),'2026-11-21T20:30:00.000Z');
 assert.equal(midnight(b.year),'2026-03-20T20:30:00.000Z');
 const n=ranked([line(1,1,'04.09.12',1,'0004',5)],now,'rev');
 assert.equal(n.envelope.periods.day.status,'ready');assert.deepEqual(n.envelope.periods.day.items,[]);
 assert.equal(n.envelope.periods.day.to,now.toISOString());assert.equal(n.envelope.periods.all.status,'partial');
});
test('sale, return, negative line, cancelled/retired, active revision and no preorder or purchase',()=>{
 const rows=[
 line(1,1,'04.09.12',100,'9',5),
 line(2,-1,'05.09.29',1,'01',999), // superseded, must not subtract again
 line(3,1,'05.09.29',1,'01',10),
 line(4,1,'05.09.29',1,'01',-1),
 line(5,14,'05.09.29',2,'01',4),
 line(6,-14,'05.09.29',3,'02',200), // cancelled return does not add
 line(7,1,'05.09.29',4,'02','5.1'),
 line(8,1,'05.09.29',5,'03','0.1'),
 line(9,1,'05.09.29',5,'03','5.0'),
 line(10,19,'05.09.29',6,'99',999),
 line(11,2,'05.09.29',7,'98',999),
 line(12,-1,'05.09.29',8,'97',999),
 line(13,1,'05.09.28',9,'10',100)
 ];
 const n=ranked(rows,now,'rev');
 assert.deepEqual(ids(n,'day'),['02','03','01']);
 assert.deepEqual(ids(n,'week'),['10','02','03','01']);
 assert.deepEqual(n.envelope.periods.day.items,[{product_code:'02',rank:1},{product_code:'03',rank:2},{product_code:'01',rank:3}]);
 assert.equal(n.diagnostics.corrected_groups,1);assert.equal(n.diagnostics.retired_only,2);
 assert.ok(!JSON.stringify(n.envelope).includes('PRIVATE'));assert.ok(!JSON.stringify(n.envelope).includes('quantity'));
});
test('hold ambiguous simultaneous document and later retirement; no invented total or rank',()=>{
 const rows=[line(1,1,'04.09.12',100,'9',5),line(2,1,'05.09.29',1,'01',10),line(3,1,'05.09.29',1,'02',10,{account:'888'}),line(4,1,'05.09.29',2,'03',5),line(5,-1,'05.09.29',2,'03',5),line(6,1,'05.09.29',3,'04',1)];
 const n=ranked(rows,now,'rev');
 assert.equal(n.envelope.periods.day.status,'partial');assert.deepEqual(ids(n,'day'),['04']);assert.equal(n.diagnostics.held_groups,2);
 assert.throws(()=>ranked([rows[0],rows[0]],now,'rev'),/native_record_identity/);
});
test('48 cap and stable textual ties',()=>{
 const rows=Array.from({length:60},(_,i)=>line(i+1,1,'05.09.29',i+1,String(i+1).padStart(3,'0'),1));
 const n=ranked(rows,now,'rev');assert.equal(ids(n,'day').length,48);assert.equal(ids(n,'day')[0],'001');assert.equal(ids(n,'day')[47],'048');
 const future=ranked([line(1,1,'05.10.01',1,'1',9)],now,'rev');assert.equal(future.envelope.periods.day.status,'unavailable');
});
