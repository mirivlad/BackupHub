import {test,expect} from '@playwright/test';
import fs from 'node:fs';
import path from 'node:path';

const longJob='Ежедневная резервная копия бухгалтерской базы 1С: Бухгалтерия предприятия 3.0 (продакшн-кластер)';
const longSource='Файловый сервер бухгалтерии — \\\\fileserver-01\\Бухгалтерия\\РегламентированнаяОтчетность';
const longStorage='Основное хранилище KP-Storage (RAID-6, основной сайт)';
const longError='Restic: repository damaged: pack 9f8e7d6c5b4a43218fedcba987654321: invalid data returned; проверьте целостность репозитория и доступность хранилища. Дополнительная диагностика содержит длинное пояснение без внутренних путей.';
const longUuid='123e4567-e89b-12d3-a456-426614174000';
const snapshotUuid='9f8e7d6c-5b4a-4321-8fed-cba987654321';
const base={reported_blobs:null,reported_size:null,prune_reported_blobs:null,prune_reported_size:null};

const source={id:'fixture-source',name:longSource,kind:'sftp',host:'fixture.invalid',share:'',path:'/data',username:'fixture',database:'',capture_mode:'mount_incremental',full_interval_days:7,access_status:'ok'};
const job={id:'fixture-job',name:longJob,source_id:source.id,source_name:source.name,repository_id:'primary',schedule:{mode:'daily',hour:2,minute:0,timezone:'UTC',first_run:'2099-01-01T02:00',days_of_week:'',interval_value:0,interval_unit:''},enabled:true,next_run:'2099-01-01T02:00:00Z',running:false,manual_queued:false,retry_count:3,retry_interval_minutes:30};
const storage={id:'primary',name:longStorage,path:'/backup/test',status:'available',free_bytes:1000000000,password_mode:'password',metadata_check:{state:'not_run'},data_check:{state:'not_run'}};

function representativeItems(){
 const jobMeta={job_id:job.id,job_name:longJob,source_id:source.id,source_name:longSource,repository_id:'primary',repository_name:longStorage};
 const items=[
  {...base,id:'backup-running',type:'backup',kind:'backup',state:'running',trigger:'manual',...jobMeta,
   operation_id:'11111111-2222-3333-4444-555555555555',attempts:2,
   created_at:'2026-12-30T11:55:00Z',started_at:'2026-12-30T11:55:00Z',
   detail:'Копирование выполняется: чтение длинного пути источника и передача данных в хранилище.'},
  {...base,id:'backup-failed-long',type:'backup',kind:'backup',state:'failed',trigger:'scheduled',...jobMeta,
   operation_id:'aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee',attempts:1,
   created_at:'2026-12-30T11:40:00Z',started_at:'2026-12-30T11:40:00Z',finished_at:'2026-12-30T11:42:00Z',duration_ms:120000,
   failure_code:'source_unavailable',failure_reason:longError,detail:longError,
   notes:'Автоматически снята устаревшая блокировка Restic: процесс Restic на этом узле не запущен.\nПовтор запланирован после восстановления доступа к источнику.'},
  {...base,id:'retention-long',type:'retention',kind:'retention',state:'passed',trigger:'manual',...jobMeta,
   operation_id:'bbbbbbbb-cccc-dddd-eeee-ffffffffffff',attempts:1,
   created_at:'2026-12-30T11:30:00Z',started_at:'2026-12-30T11:30:00Z',finished_at:'2026-12-30T11:30:05Z',duration_ms:5000,
   planned_delete:12,deleted_count:10,not_deleted:2,skipped_count:1,failed_count:1,
   detail:'Удалено снимков: 10 из запланированных 12 (не удалено: 2). Длинное пояснение результата ротации.',
   items:[
    {snapshot_id:'11111111-1111-4111-8111-111111111111',state:'done'},
    {snapshot_id:'22222222-2222-4222-8222-222222222222',state:'restic_removed',detail:'Данные Restic удалены, манифест ещё не удалён'},
    {snapshot_id:'33333333-3333-4333-8333-333333333333',state:'failed',detail:longError}
   ],
   prune_run_id:'prune-auto-123e4567-e89b-12d3-a456-426614174000',prune_state:'passed',
   prune_reported_blobs:1234567,prune_reported_size:'1.25 GiB',prune_attempts:2},
  {...base,id:'prune-auto',type:'prune',kind:'prune',state:'passed',trigger:'manual',origin:'retention',
   repository_id:'primary',repository_name:longStorage,
   created_at:'2026-12-30T11:29:55Z',started_at:'2026-12-30T11:29:55Z',finished_at:'2026-12-30T11:30:20Z',duration_ms:25000,
   reported_blobs:3456,reported_size:'12.50 MiB',
   retention_run_id:'retention-run-123e4567-e89b-12d3-a456-426614174000',retention_job_id:job.id,
   detail:'Restic prune завершён без ошибок. Restic prune: обработано 3 456 блобов / 12.50 MiB — логический объём данных, обработанных prune; это не гарантирует освобождение места на диске.'},
  {...base,id:'prune-failed-retry',type:'prune',kind:'prune',state:'failed',trigger:'manual',origin:'retention',retry_pending:true,
   repository_id:'primary',repository_name:longStorage,
   created_at:'2026-12-30T11:25:00Z',started_at:'2026-12-30T11:25:00Z',next_attempt_at:'2026-12-30T11:45:00Z',
   detail:'Restic prune завершился ошибкой: длинное сообщение об ошибке без внутренних путей; повтор будет выполнен автоматически.'},
  {...base,id:'check-failed',type:'check',kind:'data',state:'failed',trigger:'scheduled',
   repository_id:'primary',repository_name:longStorage,
   created_at:'2026-12-30T11:20:00Z',started_at:'2026-12-30T11:20:00Z',finished_at:'2026-12-30T11:21:00Z',duration_ms:60000,
   snapshot_id:snapshotUuid,snapshot_available:false,selection:'Документы/Бухгалтерия/РегламентированнаяОтчетность/2026/Декабрь/Очень длинное имя файла отчета.pdf',
   files:123456,bytes:987654321,failure_reason:longError,detail:longError},
  {...base,id:'restore-passed',type:'restore',kind:'restore',state:'passed',trigger:'manual',
   source_id:source.id,source_name:longSource,repository_id:'primary',repository_name:longStorage,
   created_at:'2026-12-30T11:10:00Z',started_at:'2026-12-30T11:10:00Z',finished_at:'2026-12-30T11:11:05Z',duration_ms:65000,
   snapshot_id:snapshotUuid,snapshot_available:true,selection:'Документы/Бухгалтерия/РегламентированнаяОтчетность/2026/Декабрь/Очень длинное имя файла отчета.pdf',
   files:42,bytes:123456789,detail:'Восстановлено файлов: 42; байт: 123456789. Размеры и SHA-256 файлов совпали.'},
  {...base,id:'backup-waiting',type:'backup',kind:'backup',state:'waiting',trigger:'manual',...jobMeta,
   operation_id:longUuid,attempts:1,retry_pending:true,
   created_at:'2026-12-30T11:05:00Z',started_at:'2026-12-30T11:05:00Z',next_attempt_at:'2026-12-30T11:20:00Z',
   detail:'Ожидает следующую попытку после ошибки. Длинное пояснение ожидания.'},
  {...base,id:'legacy-ids',type:'backup',kind:'backup',state:'passed',trigger:'manual',
   operation_id:'cccccccc-dddd-eeee-ffff-000000000000',attempts:1,
   job_id:'123e4567-e89b-12d3-a456-426614174000',source_id:'223e4567-e89b-12d3-a456-426614174111',repository_id:'323e4567-e89b-12d3-a456-426614174222',
   created_at:'2026-12-30T10:50:00Z',started_at:'2026-12-30T10:50:00Z',finished_at:'2026-12-30T10:51:00Z',duration_ms:60000},
  {...base,id:'backup-interrupted',type:'backup',kind:'backup',state:'interrupted',trigger:'scheduled',...jobMeta,
   operation_id:'dddddddd-eeee-ffff-0000-111111111111',attempts:1,
   created_at:'2026-12-30T10:40:00Z',started_at:'2026-12-30T10:40:00Z',finished_at:'2026-12-30T10:40:05Z',duration_ms:5000,
   detail:'Операция прервана при перезапуске службы. Длинное пояснение прерывания.'}
 ];
 const baseTime=Date.parse('2026-11-01T10:00:00Z');
 for(let i=0;i<17;i++){
  items.push({...base,id:'filler-'+i,type:'backup',kind:'backup',state:'passed',trigger:'scheduled',...jobMeta,
   operation_id:'filler-operation-'+i,attempts:1,
   created_at:new Date(baseTime+i*3600000).toISOString(),started_at:new Date(baseTime+i*3600000).toISOString(),
   finished_at:new Date(baseTime+i*3600000+1000).toISOString(),duration_ms:1000});
 }
 return items;
}
const journalItems=representativeItems();

function journalPage(q,items=journalItems){
 let list=[...items];
 for(const [key,param] of [['type','type'],['state','state'],['job_id','job_id'],['source_id','source_id'],['repository_id','repository_id']]){
  const value=q.get(param);
  if(value)list=list.filter(item=>item[key]===value);
 }
 if(q.get('from')){const from=Date.parse(q.get('from'));list=list.filter(item=>Date.parse(item.started_at??item.created_at)>=from);}
 if(q.get('to')){const to=Date.parse(q.get('to'));list=list.filter(item=>Date.parse(item.started_at??item.created_at)<to);}
 const sort=q.get('sort')??'time',order=q.get('order')??'desc';
 const compare=(a,b)=>{
  let diff=0;
  if(sort==='type')diff=a.type.localeCompare(b.type);
  else if(sort==='state')diff=a.state.localeCompare(b.state);
  else if(sort==='duration')diff=(a.duration_ms??-1)-(b.duration_ms??-1);
  else diff=Date.parse(a.started_at??a.created_at)-Date.parse(b.started_at??b.created_at);
  if(diff===0){const timeDiff=Date.parse(b.started_at??b.created_at)-Date.parse(a.started_at??a.created_at);if(timeDiff!==0)return timeDiff;diff=a.type.localeCompare(b.type)||a.id.localeCompare(b.id);}
  return order==='asc'?diff:-diff;
 };
 list.sort(compare);
 const total=list.length,limit=Number(q.get('limit')??25),offset=Number(q.get('offset')??0);
 return {items:list.slice(offset,offset+limit),total,limit,offset};
}

async function installFixture(page,{items=journalItems}={}){
 const routes={
  '/setup/status':{setup_required:false},'/auth/me':{id:'fixture',username:'fixture',role:'administrator'},
  '/health':{service:'running',version:'0.9.3',build_commit:'fixture-build',backups_available:true,timestamp:'2026-12-30T12:00:00Z'},
  '/system/identity':{instance_uuid:'fixture',schema_version:20,production_ready:false},
  '/backup/sources':{sources:[source]},'/backup/storages':{storages:[storage]},'/backup/jobs':{jobs:[job]},
  '/backup/snapshot-summary':{sources:[]},'/backup/runs':{runs:[]},
  '/backup/storages/primary/checks':{schedule:{mode:'metadata',interval_hours:0},runs:[],prunes:[]}
 };
 await page.route('**/api/v1/**',async route=>{
  const req=route.request(),url=new URL(req.url()),p=url.pathname.slice(7);
  const body=p==='/backup/journal'?journalPage(url.searchParams,items):routes[p];
  await route.fulfill({status:body===undefined?404:200,json:body??{error:'fixture endpoint unavailable'}});
 });
}

async function capture(page,name){
 const dir=process.env.JOURNAL_SCREENSHOT_DIR;
 if(!dir)return;
 fs.mkdirSync(dir,{recursive:true});
 await page.screenshot({path:path.join(dir,name+'.png')});
}

async function layoutSnapshot(page){
 return await page.evaluate(()=>{
  const round=n=>Math.round(n*10)/10;
  const R=element=>{const r=element.getBoundingClientRect();return {left:round(r.left),right:round(r.right),top:round(r.top),bottom:round(r.bottom),width:round(r.width),height:round(r.height)};};
  const doc=document.documentElement;
  const card=document.querySelector('.journal-card');
  const scroller=document.querySelector('.journal-card .table-scroll');
  const table=document.querySelector('.journal-table');
  const filters=document.querySelector('.journal-filters');
  const pagination=document.querySelector('.pagination');
  const rows=[...document.querySelectorAll('.journal-table tbody tr')];
  const cellInfo=[];
  for(const [rowIndex,row] of rows.entries()){
   for(const [colIndex,td] of [...row.querySelectorAll(':scope>td')].entries()){
    const style=getComputedStyle(td),cellRect=R(td),overflow=[];
    for(const el of td.querySelectorAll('*')){
     const s=getComputedStyle(el);
     if(s.display==='none'||s.visibility==='hidden')continue;
     const er=R(el);
     if(er.width===0&&er.height===0)continue;
     if(er.left<cellRect.left-1||er.right>cellRect.right+1)overflow.push({tag:el.tagName,cls:String(el.className),text:(el.textContent||'').trim().slice(0,60),left:er.left,right:er.right,cellLeft:cellRect.left,cellRight:cellRect.right});
    }
    cellInfo.push({row:rowIndex,col:colIndex,text:(td.textContent||'').trim().slice(0,60),whiteSpace:style.whiteSpace,overflowWrap:style.overflowWrap,scrollWidth:td.scrollWidth,clientWidth:td.clientWidth,rect:cellRect,overflow});
   }
  }
  const subElements=[...document.querySelectorAll('.journal-table tbody .subline')];
  const sublines=subElements.map(el=>({display:getComputedStyle(el).display,fontSize:getComputedStyle(el).fontSize,color:getComputedStyle(el).color,text:el.textContent.trim().slice(0,40)}));
  const startLineChecks=[];
  for(const row of rows){
   const td=row.querySelector('td:nth-child(1)'),main=td.querySelector('.cell-main'),sub=td.querySelector('.subline');
   if(main&&sub){const m=R(main),s=R(sub);startLineChecks.push({mainBottom:m.bottom,subTop:s.top,separate:s.top>=m.bottom-1});}
  }
  const metaChecks=[];
  for(const row of rows){
   const cell=row.querySelector('td:nth-child(3)'),lines=[...cell.querySelectorAll('.meta-line')],rects=lines.map(el=>R(el));
   metaChecks.push({count:lines.length,texts:lines.map(el=>(el.textContent||'').trim()),rects,separate:rects.every((r,i)=>i===0||r.top>=rects[i-1].bottom-1)});
  }
  const mainElement=document.querySelector('.journal-table tbody strong'),mainStyle=mainElement?getComputedStyle(mainElement):null;
  const subStyle=subElements.length?getComputedStyle(subElements[0]):null;
  const paginationButtons=[...document.querySelectorAll('.pagination button')].map(el=>({text:el.textContent.trim(),...R(el),disabled:el.disabled}));
  const filterControls=[...document.querySelectorAll('.journal-filters select,.journal-filters input,.journal-filters button')].map(el=>({tag:el.tagName,label:el.getAttribute('aria-label')||el.textContent.trim(),...R(el)}));
  const lineCount=element=>{const range=document.createRange();range.selectNodeContents(element);return [...range.getClientRects()].filter(r=>r.width>0&&r.height>0).length;};
  const headers=[...document.querySelectorAll('.journal-table thead th')].map(el=>({text:el.textContent.trim(),lines:lineCount(el),...R(el)}));
  const statuses=[...document.querySelectorAll('.journal-table tbody .status')].map(el=>({text:el.textContent.trim(),lines:lineCount(el),...R(el)}));
  const runDetail=[...document.querySelectorAll('.run-detail')].map(el=>{const r=R(el);return {left:r.left,right:r.right,width:r.width,scrollWidth:el.scrollWidth,clientWidth:el.clientWidth,texts:[...el.querySelectorAll('.run-detail-text')].map(x=>({height:R(x).height,scrollWidth:x.scrollWidth,clientWidth:x.clientWidth}))};});
  return {
   viewport:{width:innerWidth,height:innerHeight},
   document:{clientWidth:doc.clientWidth,scrollWidth:doc.scrollWidth,bodyScrollWidth:document.body.scrollWidth},
   card:R(card),scroller:{...R(scroller),scrollWidth:scroller.scrollWidth,clientWidth:scroller.clientWidth,overflowX:getComputedStyle(scroller).overflowX},
   table:{...R(table),scrollWidth:table.scrollWidth,clientWidth:table.clientWidth},
   filters:{...R(filters),scrollWidth:filters.scrollWidth,clientWidth:filters.clientWidth},
   pagination:R(pagination),paginationButtons,filterControls,headers,statuses,cellInfo,sublines,startLineChecks,metaChecks,runDetail,
   mainColor:mainStyle?.color,mainFontSize:mainStyle?.fontSize,subColor:subStyle?.color,subFontSize:subStyle?.fontSize
  };
 });
}

async function assertJournalGeometry(page,{label,narrow=false}){
 const m=await layoutSnapshot(page);
 expect(m.document.scrollWidth,`${label}: document horizontal overflow`).toBeLessThanOrEqual(m.viewport.width+1);
 expect(m.document.bodyScrollWidth,`${label}: body horizontal overflow`).toBeLessThanOrEqual(m.viewport.width+1);
 expect(m.card.left,`${label}: card left`).toBeGreaterThanOrEqual(-1);
 expect(m.card.right,`${label}: card right`).toBeLessThanOrEqual(m.viewport.width+1);
 expect(m.filters.left,`${label}: filters left`).toBeGreaterThanOrEqual(m.card.left-1);
 expect(m.filters.right,`${label}: filters right`).toBeLessThanOrEqual(m.card.right+1);
 expect(m.filters.scrollWidth,`${label}: filters overflow`).toBeLessThanOrEqual(m.filters.clientWidth+1);
 expect(m.scroller.left,`${label}: scroller left`).toBeGreaterThanOrEqual(m.card.left-1);
 expect(m.scroller.right,`${label}: scroller right`).toBeLessThanOrEqual(m.card.right+1);
 expect(m.scroller.overflowX,`${label}: table wrapper scroll`).toBe('auto');
 if(narrow)expect(m.scroller.scrollWidth,`${label}: narrow table scrolls inside wrapper`).toBeGreaterThan(m.scroller.clientWidth+1);
 else expect(m.scroller.scrollWidth,`${label}: desktop table fits wrapper`).toBeLessThanOrEqual(m.scroller.clientWidth+1);
 expect(m.pagination.left,`${label}: pagination left`).toBeGreaterThanOrEqual(m.card.left-1);
 expect(m.pagination.right,`${label}: pagination right`).toBeLessThanOrEqual(m.card.right+1);
 expect(m.paginationButtons.length,`${label}: pagination buttons`).toBe(2);
 const durationHeader=m.headers.find(header=>header.text==='Длительность');
 expect(durationHeader,`${label}: duration header`).toBeTruthy();
 expect(durationHeader.lines,`${label}: duration header stays on one line`).toBe(1);
 const runningStatus=m.statuses.find(status=>status.text==='Выполняется');
 expect(runningStatus,`${label}: running status badge`).toBeTruthy();
 expect(runningStatus.lines,`${label}: running status stays on one line`).toBe(1);
 expect(m.statuses.some(status=>status.text==='Ошибка · ожидает повтора'),`${label}: long retry status present`).toBe(true);
 for(const button of m.paginationButtons){
  expect(button.width,`${label}: pagination ${button.text} width`).toBeGreaterThan(40);
  expect(button.height,`${label}: pagination ${button.text} height`).toBeGreaterThanOrEqual(32);
  expect(button.left,`${label}: pagination ${button.text} left`).toBeGreaterThanOrEqual(-1);
  expect(button.right,`${label}: pagination ${button.text} right`).toBeLessThanOrEqual(m.viewport.width+1);
  expect(button.right,`${label}: pagination ${button.text} inside card`).toBeLessThanOrEqual(m.card.right+1);
 }
 for(const control of m.filterControls){
  expect(control.left,`${label}: filter ${control.label} left`).toBeGreaterThanOrEqual(m.card.left-1);
  expect(control.right,`${label}: filter ${control.label} right`).toBeLessThanOrEqual(m.card.right+1);
  expect(control.width,`${label}: filter ${control.label} width`).toBeGreaterThan(0);
  expect(control.height,`${label}: filter ${control.label} height`).toBeGreaterThanOrEqual(30);
 }
 for(const cell of m.cellInfo){
  expect(cell.whiteSpace,`${label}: journal cells wrap`).toBe('normal');
  expect(cell.scrollWidth,`${label}: cell ${cell.row}/${cell.col} "${cell.text}" scrollWidth ${cell.scrollWidth} > clientWidth ${cell.clientWidth} rect ${JSON.stringify(cell.rect)}`).toBeLessThanOrEqual(cell.clientWidth+1);
  expect(cell.overflow,`${label}: cell child overflow`).toEqual([]);
 }
 expect(m.sublines.length,`${label}: sublines present`).toBeGreaterThan(0);
 for(const sub of m.sublines){
  expect(sub.display,`${label}: subline is a separate block`).toBe('block');
  expect(sub.fontSize,`${label}: subline font size`).toBe('12px');
 }
 for(const check of m.startLineChecks){
  expect(check.separate,`${label}: completed line below start date`).toBe(true);
 }
 for(const meta of m.metaChecks){
  expect(meta.separate,`${label}: metadata values are separate lines`).toBe(true);
 }
 expect(m.metaChecks.some(meta=>meta.count===3),`${label}: metadata rows contain three lines`).toBe(true);
 expect(m.runDetail.length,`${label}: details cells present`).toBeGreaterThan(0);
 for(const detail of m.runDetail){
  expect(detail.scrollWidth,`${label}: details cell scrollWidth`).toBeLessThanOrEqual(detail.clientWidth+1);
  for(const text of detail.texts)expect(text.scrollWidth,`${label}: detail text scrollWidth`).toBeLessThanOrEqual(text.clientWidth+1);
 }
 expect(m.subColor,`${label}: secondary color differs from primary`).not.toBe(m.mainColor);
 expect(parseFloat(m.subFontSize),`${label}: secondary font not larger than primary`).toBeLessThanOrEqual(parseFloat(m.mainFontSize));
}

test('journal layout stays inside the page at desktop and narrow widths',async({page})=>{
 await installFixture(page);
 const prefix=process.env.JOURNAL_SCREENSHOT_PREFIX||'journal';
 const viewports=[
  {label:'1280x720',width:1280,height:720,narrow:false},
  {label:'1366x768',width:1366,height:768,narrow:false},
  {label:'1920x1080',width:1920,height:1080,narrow:false},
  {label:'390x844',width:390,height:844,narrow:true}
 ];
 for(const viewport of viewports){
  await page.setViewportSize({width:viewport.width,height:viewport.height});
  await page.goto('/#/overview');
  await page.goto('/#/runs');
  await expect(page.locator('.journal-table tbody tr')).toHaveCount(25);
  await expect(page.getByText('1–25 из 27')).toBeVisible();
  await page.evaluate(()=>window.scrollTo(0,0));
  await capture(page,`${prefix}-${viewport.label}-top`);
  await assertJournalGeometry(page,{label:viewport.label,narrow:viewport.narrow});
  if(viewport.narrow){
   const scroller=page.locator('.journal-card .table-scroll');
   await page.locator('.journal-table').scrollIntoViewIfNeeded();
   await capture(page,`${prefix}-${viewport.label}-table`);
   await scroller.evaluate(el=>{el.scrollLeft=el.scrollWidth;});
   const firstRowLastCell=page.locator('.journal-table tbody tr').first().locator('td').last();
   const lastCellBox=await firstRowLastCell.boundingBox();
   expect(lastCellBox.x,`${viewport.label}: rightmost cell reachable`).toBeGreaterThanOrEqual(0);
   expect(lastCellBox.x+lastCellBox.width,`${viewport.label}: rightmost cell inside viewport`).toBeLessThanOrEqual(viewport.width);
   const infoButton=page.getByRole('button',{name:'Подробности ошибки'}).first();
   await infoButton.scrollIntoViewIfNeeded();
   await expect(infoButton).toBeVisible();
   const infoBox=await infoButton.boundingBox();
   expect(infoBox.x,`${viewport.label}: action reachable after table scroll`).toBeGreaterThanOrEqual(0);
   expect(infoBox.x+infoBox.width,`${viewport.label}: action inside viewport`).toBeLessThanOrEqual(viewport.width);
   await capture(page,`${prefix}-${viewport.label}-right`);
   await infoButton.click();
   const dialog=page.getByRole('dialog',{name:'Подробности ошибки'});
   await expect(dialog).toBeVisible();
   await page.keyboard.press('Escape');
   await expect(dialog).not.toBeVisible();
   await scroller.evaluate(el=>{el.scrollLeft=0;});
  }
  const next=page.getByRole('button',{name:'Далее',exact:true});
  await next.scrollIntoViewIfNeeded();
  await expect(next).toBeVisible();
  await capture(page,`${prefix}-${viewport.label}-bottom`);
  const nextBox=await next.boundingBox();
  expect(nextBox.width,`${viewport.label}: next button width`).toBeGreaterThan(40);
  expect(nextBox.height,`${viewport.label}: next button height`).toBeGreaterThanOrEqual(32);
  await next.click();
  await expect(page.getByText('26–27 из 27')).toBeVisible();
  await expect(page.locator('.journal-table tbody tr')).toHaveCount(2);
  await page.getByRole('button',{name:'Назад',exact:true}).click();
  await expect(page.getByText('1–25 из 27')).toBeVisible();
 }
});

test('journal shows separate metadata lines, completed time, details and error dialog',async({page})=>{
 await installFixture(page);
 await page.setViewportSize({width:1280,height:720});
 await page.goto('/#/runs');
 await expect(page.locator('.journal-table tbody tr')).toHaveCount(25);
 const failedRow=page.locator('.journal-table tbody tr').filter({hasText:'Источник отсутствует или скрыт ограничениями службы'});
 await expect(failedRow).toHaveCount(1);
 const failedCells=failedRow.locator('td');
 await expect(failedCells.nth(0).locator('.cell-main')).toHaveText(/\d{2}\.\d{2}\.\d{4}, \d{2}:\d{2}/);
 await expect(failedCells.nth(0).locator('.subline')).toContainText('Завершено');
 const failedMeta=failedCells.nth(2).locator('.meta-line');
 await expect(failedMeta).toHaveCount(3);
 await expect(failedMeta.nth(0)).toHaveText(longJob);
 await expect(failedMeta.nth(1)).toHaveText(longSource);
 await expect(failedMeta.nth(2)).toHaveText(longStorage);
 const legacyRow=page.locator('.journal-table tbody tr').filter({hasText:'123e4567-e89b-12d3-a456-426614174000'});
 await expect(legacyRow).toHaveCount(1);
 const legacyMeta=legacyRow.locator('td').nth(2).locator('.meta-line');
 await expect(legacyMeta).toHaveCount(3);
 await expect(legacyMeta.nth(0)).toContainText('123e4567-e89b-12d3-a456-426614174000');
 await expect(legacyMeta.nth(1)).toContainText('223e4567-e89b-12d3-a456-426614174111');
 await expect(legacyMeta.nth(2)).toContainText('323e4567-e89b-12d3-a456-426614174222');
 const pruneRow=page.locator('.journal-table tbody tr').filter({hasText:'Связана с ротацией'});
 await expect(pruneRow).toHaveCount(1);
 await expect(pruneRow.locator('td').nth(2).locator('.meta-line')).toHaveCount(1);
 await expect(pruneRow.locator('td').nth(2).locator('.meta-line')).toHaveText(longStorage);
 const retentionRow=page.locator('.journal-table tbody tr').filter({hasText:'Запланировано: 12'});
 await expect(retentionRow).toHaveCount(1);
 await retentionRow.getByText('Точные снимки (3)').click();
 await expect(retentionRow.getByText('Данные Restic удалены, манифест ещё не удалён')).toBeVisible();
 const checksButton=retentionRow.getByRole('button',{name:'Проверки хранилища'});
 await expect(checksButton).toBeVisible();
 const checksBox=await checksButton.boundingBox();
 expect(checksBox.height).toBeGreaterThanOrEqual(24);
 await assertJournalGeometry(page,{label:'1280 details open',narrow:false});
 await failedRow.getByRole('button',{name:'Подробности ошибки'}).click();
 const dialog=page.getByRole('dialog',{name:'Подробности ошибки'});
 await expect(dialog).toBeVisible();
 await expect(dialog).toContainText(longError);
 const dialogBox=await dialog.boundingBox();
 expect(dialogBox.x).toBeGreaterThanOrEqual(0);
 expect(dialogBox.x+dialogBox.width).toBeLessThanOrEqual(1280);
 await page.keyboard.press('Escape');
 await expect(dialog).not.toBeVisible();
 await failedRow.getByText('Ожидания, повторы и unlock').click();
 await expect(failedRow.locator('.journal-notes pre')).toContainText('Повтор запланирован');
 await checksButton.click();
 await expect(page).toHaveURL(/#\/storages\/primary\/checks$/);
});

test('journal renders equal names per role and handles missing metadata fields without page errors',async({page})=>{
 const pageErrors=[],consoleErrors=[];
 page.on('pageerror',error=>pageErrors.push(error.message));
 page.on('console',message=>{if(message.type()==='error')consoleErrors.push(message.text());});
 const sameName='Одинаковое имя';
 const item=(id,started,fields)=>({...base,id,type:'backup',kind:'backup',state:'passed',trigger:'manual',
  created_at:started,started_at:started,finished_at:started,duration_ms:1000,attempts:1,...fields});
 const items=[
  item('same-names','2026-12-30T12:00:00Z',{job_id:job.id,job_name:sameName,source_id:source.id,source_name:sameName,repository_id:storage.id,repository_name:sameName}),
  item('missing-job','2026-12-30T11:50:00Z',{source_id:source.id,source_name:'Источник без задания',repository_id:storage.id,repository_name:'Хранилище без задания'}),
  item('missing-source','2026-12-30T11:40:00Z',{job_id:job.id,job_name:'Задание без источника',repository_id:storage.id,repository_name:'Хранилище без источника'}),
  item('missing-storage','2026-12-30T11:30:00Z',{job_id:job.id,job_name:'Задание без хранилища',source_id:source.id,source_name:'Источник без хранилища'}),
  item('only-job','2026-12-30T11:20:00Z',{job_id:job.id,job_name:'Только задание'}),
  item('only-source','2026-12-30T11:10:00Z',{source_id:source.id,source_name:'Только источник'}),
  item('only-repository','2026-12-30T11:00:00Z',{repository_id:storage.id,repository_name:'Только хранилище'}),
  item('missing-all','2026-12-30T10:50:00Z',{detail:'Запись без метаданных'})
 ];
 await installFixture(page,{items});
 await page.goto('/#/runs');
 await expect(page.getByRole('heading',{level:1,name:'Журнал выполнения'})).toBeVisible();
 await expect(page.locator('.journal-table tbody tr')).toHaveCount(items.length);
 const rowFor=text=>page.locator('.journal-table tbody tr').filter({hasText:text});
 const sameRow=rowFor(sameName);
 await expect(sameRow).toHaveCount(1);
 const sameMeta=sameRow.locator('td').nth(2).locator('.meta-line');
 await expect(sameMeta).toHaveCount(3);
 await expect(sameMeta.nth(0)).toHaveText(sameName);
 await expect(sameMeta.nth(1)).toHaveText(sameName);
 await expect(sameMeta.nth(2)).toHaveText(sameName);
 const sameBoxes=await sameMeta.evaluateAll(elements=>elements.map(element=>{
  const rect=element.getBoundingClientRect();
  return {tag:element.tagName,text:element.textContent.trim(),top:rect.top,bottom:rect.bottom};
 }));
 expect(sameBoxes.map(box=>box.tag)).toEqual(['STRONG','SMALL','SMALL']);
 expect(sameBoxes[1].top).toBeGreaterThanOrEqual(sameBoxes[0].bottom-1);
 expect(sameBoxes[2].top).toBeGreaterThanOrEqual(sameBoxes[1].bottom-1);

 const metadataExpectations=[
  ['Источник без задания',['Источник без задания','Хранилище без задания']],
  ['Задание без источника',['Задание без источника','Хранилище без источника']],
  ['Задание без хранилища',['Задание без хранилища','Источник без хранилища']],
  ['Только задание',['Только задание']],
  ['Только источник',['Только источник']],
  ['Только хранилище',['Только хранилище']]
 ];
 for(const [marker,expected] of metadataExpectations){
  const row=rowFor(marker);
  await expect(row,`metadata row ${marker}`).toHaveCount(1);
  const lines=row.locator('td').nth(2).locator('.meta-line');
  await expect(lines).toHaveCount(expected.length);
  for(const [index,text] of expected.entries())await expect(lines.nth(index)).toHaveText(text);
 }
 const missingAll=rowFor('Запись без метаданных');
 await expect(missingAll).toHaveCount(1);
 await expect(missingAll.locator('td').nth(2)).toHaveText('—');
 await expect(missingAll.locator('.meta-line')).toHaveCount(0);
 expect(pageErrors,`page errors: ${pageErrors.join('; ')}`).toEqual([]);
 expect(consoleErrors,`console errors: ${consoleErrors.join('; ')}`).toEqual([]);
 await capture(page,`${process.env.JOURNAL_SCREENSHOT_PREFIX||'journal'}-equal-names`);
});

