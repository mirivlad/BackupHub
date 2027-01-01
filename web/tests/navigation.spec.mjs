import {test,expect} from '@playwright/test';
const source={id:'fixture-source',name:'Тестовый источник',kind:'sftp',host:'fixture.invalid',share:'',path:'/data',username:'fixture',database:'',capture_mode:'mount_incremental',full_interval_days:7,access_status:'ok'};
const job={id:'fixture-job',name:'Тестовое задание',source_id:source.id,source_name:source.name,repository_id:'primary',schedule:{mode:'daily',hour:2,minute:0,timezone:'UTC',first_run:'2099-01-01T02:00',days_of_week:'',interval_value:0,interval_unit:''},enabled:true,next_run:'2099-01-01T02:00:00Z',running:false,manual_queued:false,retry_count:3,retry_interval_minutes:30};
const snapshot={id:'fixture-snapshot',source_id:source.id,source_name:source.name,repository_id:'primary',kind:'sftp',created_at:'2026-12-11T12:00:00Z',verification:'data_sha256_verified',fidelity:'basic_metadata',consistency:'metadata_incremental',can_test_restore:false,restore_check:{state:'not_run'}};
const storage={id:'primary',name:'Тестовое хранилище',path:'/backup/test',status:'available',free_bytes:1000000000,password_mode:'password',metadata_check:{state:'not_run'},data_check:{state:'not_run'}};
async function fixture(page,{role='administrator',offline=false,failCheck=false,failedRuns=[],journalItems=null,auditEvents=[],snapshotFiles=null,runningJob=false,jobProgress=null}={}){
 let sources=[{...source}],jobs=[{...job,running:runningJob,current_state:runningJob?'capturing':undefined,progress:jobProgress}],created=0,restored=[],pinned=false,retentionConflict=false;
 const oldSnapshotId='fixture-old-snapshot';
 const oldSnapshot={...snapshot,id:oldSnapshotId,created_at:'2026-11-01T12:00:00Z'};
 let retentionPolicy={enabled:false,keep_last:0,daily_days:0,weekly_weeks:0,monthly_months:0,yearly_years:0,min_age_days:0,timezone:'UTC',schedule_interval_hours:0};
 let retentionRuns=[],pruneRuns=[];
 function retentionPreview(policy){const keepReasons=policy.enabled?['Актуальная последняя успешно проверенная копия','Снимок закреплён']:['Режим без удаления: снимок сохраняется','Актуальная последняя успешно проверенная копия'];return {policy:{...policy},keep:[{snapshot_id:snapshot.id,committed_at:snapshot.created_at,verification:snapshot.verification,pinned,action:'keep',reason:keepReasons.join('; '),reasons:keepReasons}],delete:policy.enabled?[{snapshot_id:oldSnapshot.id,committed_at:oldSnapshot.created_at,verification:oldSnapshot.verification,pinned:false,action:'delete',reason:'Удаляется по политике хранения'}]:[],excluded:[{snapshot_id:'fixture-legacy-snapshot',committed_at:'2026-10-01T12:00:00Z',verification:snapshot.verification,pinned:false,action:'exclude',reason:'Принадлежность заданию не подтверждена (старый или восстановленный снимок) — снимок сохранён'}],excluded_other_jobs:0};}
 function retentionStatus(){return {job_id:job.id,policy:{...retentionPolicy},preview:retentionPreview(retentionPolicy),runs:retentionRuns,next_run:retentionPolicy.enabled&&retentionPolicy.schedule_interval_hours>0?'2099-01-01T01:00:00Z':undefined};}
 const journalBase=journalItems??failedRuns.map(run=>({
  id:run.id,type:'backup',kind:'backup',state:run.state==='completed'?'passed':(!run.finished_at&&!['failed','interrupted','cancelled'].includes(run.state)?'running':run.state),trigger:run.trigger??'manual',
  job_id:job.id,job_name:job.name,source_id:source.id,source_name:source.name,repository_id:'primary',repository_name:storage.name,
  created_at:run.started_at,started_at:run.started_at,finished_at:run.finished_at,
  duration_ms:run.finished_at?Math.max(0,Date.parse(run.finished_at)-Date.parse(run.started_at)):undefined,
  attempts:run.attempt,failure_code:run.failure_code,failure_reason:run.failure_detail,operation_id:run.operation_id,
  next_attempt_at:run.next_retry,retry_pending:run.operation_state==='waiting',notes:run.notes,backup_progress:run.progress,
  reported_blobs:null,reported_size:null,prune_reported_blobs:null,prune_reported_size:null
 }));
 function journalPage(q){
  let list=[...journalBase];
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
  const total=list.length,limit=Number(q.get('limit')??50),offset=Number(q.get('offset')??0);
  return {items:list.slice(offset,offset+limit),total,limit,offset};
 }
 const routes={
 '/setup/status':{setup_required:false},'/auth/me':{id:'fixture',username:'fixture',role},
 '/health':{service:'running',version:'0.9.2',build_commit:'fixture-build',backups_available:true,timestamp:'2026-12-14T12:00:00Z'},
 '/system/identity':{instance_uuid:'fixture',schema_version:16,production_ready:false},'/audit':{events:auditEvents},
 '/backup/storages':{storages:[{...storage,status:offline?'unavailable':'available'}]},
 '/backup/snapshot-summary':{sources:[{source_id:source.id,count:1,latest:snapshot}]},
 '/backup/runs':{runs:failedRuns},'/backup/snapshots':{snapshots:[snapshot],total:1},'/backup/snapshots/fixture-snapshot':snapshot,
 '/backup/snapshots/fixture-snapshot/files':{files:snapshotFiles??[{path:'report.txt',name:'report.txt',type:'file',size:10,modified:'2026-12-11T12:00:00Z'}],directory:'.',has_more:false,offset:0,limit:120},
 '/backup/workload':{timezone:'UTC',days:Array.from({length:7},(_,i)=>({date:'2099-01-0'+(i+1),weekday:i,hours:Array.from({length:24},(_,h)=>({planned:i===0&&h===0?1:0,overlap:false,unknown:false,past:false,observed_seconds:0,busy_seconds:0,items:i===0&&h===0?[{job_id:job.id,job_name:job.name,start:'2099-01-01T00:00:00Z'}]:[]}))})),planned_runs:1,overlap_hours:0,unmeasured_jobs:1,active_job:false,truncated:false,busy_seconds:0,observed_seconds:0,history_days:7},
 '/backup/storages/mounts':{mounts:[{path:'/mnt/test',filesystem:'ext4',free_bytes:1000000000}]},
 '/backup/storages/browse':{entries:[]},'/system/settings':{default_repository_password_mode:'password'}
 };
 await page.route('**/api/v1/**',async route=>{
  const req=route.request(),p=new URL(req.url()).pathname.slice(7),m=req.method();
  let body=routes[p];
  if(p==='/backup/sources')body={sources};
  if(p==='/backup/jobs')body={jobs};
  if(p==='/backup/sources'&&m==='POST'){
   created++;const data=req.postDataJSON();body={...source,...data,id:'new-source'};sources.push(body);
  }
  if(p==='/backup/journal')body=journalPage(new URL(req.url()).searchParams);
  if(p==='/backup/storages/primary/checks')body={schedule:{mode:'metadata',interval_hours:0},runs:[],prunes:pruneRuns};
  if(p==='/backup/storages/primary/prune'&&m==='POST'){const run={id:'prune-1',repository_id:'primary',trigger:'manual',state:'queued',created_at:'2026-12-14T12:00:00Z',detail:''};pruneRuns=[run,...pruneRuns];body=run;}
  if(p==='/backup/snapshots')body={snapshots:[{...snapshot,pinned}],total:1};
  if(p==='/backup/snapshots/fixture-snapshot')body={...snapshot,pinned};
  if(p==='/backup/jobs/fixture-job'&&m==='PUT'){body={...jobs[0],...req.postDataJSON()};jobs[0]=body;}
  if(p==='/backup/jobs/fixture-job/retention'&&m==='GET')body=retentionStatus();
  if(p==='/backup/jobs/fixture-job/retention'&&m==='PUT'){
   if(retentionConflict){await route.fulfill({status:409,json:{error:'ротация хранения выполняется; дождитесь её завершения'}});return;}
   retentionPolicy={...req.postDataJSON()};body=retentionStatus();
  }
  if(p==='/backup/jobs/fixture-job/retention/preview'&&m==='POST')body=retentionPreview({...retentionPolicy,...req.postDataJSON()});
  if(p==='/backup/jobs/fixture-job/retention/run'&&m==='POST'){const run={id:'retention-run-1',job_id:job.id,repository_id:'primary',source_id:source.id,trigger:'manual',state:'queued',policy:{...retentionPolicy},created_at:'2026-12-14T12:00:00Z',planned_delete:1,deleted_count:0,detail:'',items:[{snapshot_id:oldSnapshot.id,committed_at:oldSnapshot.created_at,state:'planned',detail:''}]};retentionRuns=[run,...retentionRuns];body=run;}
  if(p==='/backup/snapshots/fixture-snapshot/pin'&&m==='PUT'){pinned=Boolean(req.postDataJSON().pinned);body={...snapshot,pinned};}
  if(p==='/backup/snapshots/fixture-snapshot/restore'&&m==='POST'){restored=req.postDataJSON().paths;body={directory:'/test-only/restores/fixture'};}
  if(p.endsWith('/check')&&m==='POST')body={access_status:failCheck?'auth_failed':'ok',access_hint:failCheck?'Неверный пароль':'Проверено',access_checked_at:'2026-12-14T12:00:00Z'};
  await route.fulfill({status:body===undefined?404:200,json:body??{error:'fixture endpoint unavailable'}});
 });
 return {created:()=>created,restored:()=>restored,conflictRetention:()=>{retentionConflict=true;}};
}
test('jobs editor, URL, Back/Forward, breadcrumbs and filter state',async({page})=>{
 await fixture(page);
 await page.goto('/#/jobs');
 await expect(page.getByText(job.name,{exact:true})).toBeVisible();
 await page.getByPlaceholder('Имя задания или источника').fill('Тестовое');
 await page.getByRole('button',{name:'Другие действия · Тестовое задание'}).click();
 await page.getByRole('button',{name:'Изменить',exact:true}).click();
 await expect(page).toHaveURL(/#\/jobs\/fixture-job\/edit$/);
 await expect(page.getByRole('heading',{name:'Редактирование задания',exact:true}).first()).toBeVisible();
 await expect(page.getByRole('heading',{name:/Задания резервного копирования/})).toHaveCount(0);
 await page.getByLabel('Название задания').fill('Изменённое');
 page.once('dialog',d=>d.dismiss());
 await page.goBack();
 await expect(page).toHaveURL(/#\/jobs\/fixture-job\/edit$/);
 await expect(page.getByLabel('Название задания')).toHaveValue('Изменённое');
 page.once('dialog',d=>d.accept());
 await page.getByRole('button',{name:'Отмена',exact:true}).click();
 await expect(page).toHaveURL(/#\/jobs$/);
 await expect(page.getByPlaceholder('Имя задания или источника')).toHaveValue('Тестовое');
 await page.goForward();
 await expect(page.getByLabel('Название задания')).toHaveValue(job.name);
 await page.reload();
 await expect(page.getByLabel('Название задания')).toHaveValue(job.name);
 await page.getByRole('navigation',{name:'Хлебные крошки'}).getByRole('link',{name:'Задания'}).click();
 await expect(page).toHaveURL(/#\/jobs$/);
});
test('existing job retains an offline repository and saves back to list',async({page})=>{
 await fixture(page,{offline:true});
 await page.goto('/#/jobs/fixture-job/edit');
 await expect(page.getByRole('combobox',{name:'Хранилище',exact:true})).toHaveValue('primary');
 await expect(page.getByRole('combobox',{name:'Хранилище',exact:true}).locator('option:checked')).toContainText('недоступно');
 await page.getByLabel('Название задания').fill('Сохранённое задание');
 await page.getByRole('button',{name:'Сохранить изменения',exact:true}).click();
 await expect(page).toHaveURL(/#\/jobs$/);
 await expect(page.getByText('Сохранённое задание',{exact:true})).toBeVisible();
});
test('source copies, dedicated snapshot, reload, back and saved filters',async({page})=>{
 await fixture(page);
 await page.goto('/#/jobs');
 await page.getByRole('button',{name:'Резервные копии (1)'}).click();
 await expect(page).toHaveURL(/#\/sources\/fixture-source\/copies$/);
 await page.getByLabel('Сортировка').selectOption('asc');
 await page.getByRole('button',{name:'Открыть снимок'}).click();
 await expect(page).toHaveURL(/#\/sources\/fixture-source\/copies\/snapshot\/fixture-snapshot$/);
 await expect(page.locator('.snapshot-browser')).toBeVisible();
 await expect(page.locator('.snapshot-filters')).toHaveCount(0);
 await page.goBack();
 await expect(page.getByLabel('Сортировка')).toHaveValue('asc');
 await page.goForward();
 await expect(page.locator('.snapshot-browser')).toBeVisible();
 await page.reload();
 await expect(page.locator('.snapshot-browser')).toBeVisible();
 await page.getByRole('navigation',{name:'Хлебные крошки'}).getByRole('link',{name:'Копии источника'}).click();
 await expect(page.getByRole('button',{name:'Открыть снимок'})).toBeVisible();
});
test('source saved with failed check becomes an edit route, no duplicate',async({page})=>{
 const state=await fixture(page,{failCheck:true});
 await page.goto('/#/sources/new');
 await page.getByLabel('Название источника').fill('Новый источник');
 // Local source requires only name and path.
 await page.getByRole('combobox',{name:'Тип источника'}).selectOption('local');
 await page.getByRole('textbox',{name:'Путь к каталогу'}).fill('/tmp/fixture');
 await page.getByRole('button',{name:'Добавить и проверить'}).click();
 await expect(page).toHaveURL(/#\/sources\/new-source\/edit$/);
 await expect(page.getByRole('alert')).toContainText('Неверный пароль');
 await expect(page.getByLabel('Название источника')).toHaveValue('Новый источник');
 expect(state.created()).toBe(1);
});
test('storage creation has its own page, mobile navigation and footer',async({page})=>{
 await fixture(page);
 await page.setViewportSize({width:390,height:844});
 await page.goto('/#/storages');
 await page.getByRole('button',{name:'＋ Хранилище'}).click();
 await expect(page).toHaveURL(/#\/storages\/new$/);
 await expect(page.getByRole('heading',{name:'Новое хранилище',level:1})).toBeVisible();
 await expect(page.getByRole('heading',{name:'Новое хранилище'})).toHaveCount(1);
 await expect(page.locator('.storage-grid')).toHaveCount(0);
 await page.getByRole('button',{name:'← Назад',exact:true}).click();
 await expect(page).toHaveURL(/#\/storages$/);
 await page.getByRole('link',{name:'Источники',exact:true}).click();
 await expect(page.getByRole('button',{name:source.name,exact:true})).toBeVisible();
 expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(391);
 await expect(page.locator('link[rel=icon]')).toHaveAttribute('href','/logo.svg');
 await expect(page.locator('.app-footer')).toContainText('v0.9.2');
 await expect(page.locator('.app-footer')).toContainText('fixture-buil');
 await expect(page.locator('.app-footer').getByRole('link',{name:'GitHub'})).toHaveAttribute('href','https://github.com/mirivlad/BackupHub');
});
test('viewer cannot open direct admin routes',async({page})=>{
 await fixture(page,{role:'viewer'});
 await page.goto('/#/jobs/fixture-job/edit');
 await expect(page.getByRole('heading',{name:'Нет доступа'})).toBeVisible();
 await expect(page.locator('.editor-card')).toHaveCount(0);
 await page.goto('/#/storages/new');
 await expect(page.getByRole('heading',{name:'Нет доступа'})).toBeVisible();
});

test('editor opened from workload returns to the workload',async({page})=>{
 await fixture(page);
 await page.goto('/#/workload');
 await page.getByRole('button',{name:'Редактировать задание «Тестовое задание»'}).click();
 await expect(page).toHaveURL(/#\/jobs\/fixture-job\/edit$/);
 await page.getByRole('button',{name:'Отмена',exact:true}).click();
 await expect(page).toHaveURL(/#\/workload$/);
 await expect(page.getByRole('button',{name:'Редактировать задание «Тестовое задание»'})).toBeVisible();
});

test('snapshot selection and explicit restore confirmation retain API contract',async({page})=>{
 const state=await fixture(page,{role:'restore_operator'});
 await page.goto('/#/snapshots/fixture-snapshot');
 await page.getByRole('checkbox',{name:'Выбрать report.txt'}).check();
 await expect(page.getByRole('button',{name:'Восстановить выбранное'})).toBeEnabled();
 page.once('dialog',d=>d.dismiss());
 await page.getByRole('button',{name:'Восстановить выбранное'}).click();
 expect(state.restored()).toEqual([]);
 page.once('dialog',d=>d.accept());
 await page.getByRole('button',{name:'Восстановить выбранное'}).click();
 await expect(page.getByRole('status').filter({hasText:'Восстановлено на сервере'})).toBeVisible();
 expect(state.restored()).toEqual(['report.txt']);
});
test('long Unicode folder and filename remain accessible and restore exact path',async({page})=>{
 const longDir='я'.repeat(127)+'.dir';
 const longFile='ж'.repeat(127)+'.pdf';
 const state=await fixture(page,{role:'restore_operator',snapshotFiles:[
  {path:longDir,name:longDir,type:'dir',size:0,modified:'2026-12-11T12:00:00Z'},
  {path:longFile,name:longFile,type:'file',size:1852912,modified:'2026-12-11T12:00:00Z'}
 ]});
 await page.goto('/#/snapshots/fixture-snapshot');
 await expect(page.locator('.file-item').getByRole('button',{name:longDir,exact:true})).toBeVisible();
 await expect(page.getByText(longFile,{exact:true})).toBeVisible();
 await expect(page.locator('.file-item .entry-name').filter({hasText:longFile})).toHaveAttribute('title',longFile);
 const checkbox=page.getByRole('checkbox',{name:'Выбрать '+longFile});
 await checkbox.check();
 await expect(checkbox).toBeChecked();
 await expect(page.getByRole('button',{name:'Восстановить выбранное'})).toBeEnabled();
 page.once('dialog',d=>d.accept());
 await page.getByRole('button',{name:'Восстановить выбранное'}).click();
 await expect(page.getByRole('status').filter({hasText:'Восстановлено на сервере'})).toBeVisible();
 expect(state.restored()).toEqual([longFile]);
});

test('secondary actions remain accessible in the top-layer menu',async({page})=>{
 await fixture(page);
 await page.goto('/#/jobs');
 await page.getByRole('button',{name:'Другие действия · Тестовое задание'}).click();
 await expect(page.getByRole('button',{name:'Пауза',exact:true})).toBeVisible();
 await page.keyboard.press('Escape');
 await expect(page.getByRole('button',{name:'Пауза',exact:true})).not.toBeVisible();
});

test('source rows show compact icons, tooltips and menu without duplicate heading',async({page})=>{
 await fixture(page);
 await page.goto('/#/sources');
 await expect(page.getByRole('button',{name:source.name,exact:true})).toBeVisible();
 await expect(page.locator('.dashboard .eyebrow')).toHaveCount(0);
 await expect(page.locator('.dashboard h1')).toHaveCount(1);
 await expect(page.getByRole('heading',{level:2,name:/Источники/})).toHaveCount(0);
 const row=page.locator('tbody tr').filter({hasText:source.name});
 await expect(row.getByRole('button',{name:'Доступ: Доступен'})).toHaveAttribute('title','Доступ: Доступен');
 await expect(row.getByRole('button',{name:'Резервные копии (1)'})).toHaveText('1');
 const clock=row.getByRole('button',{name:/Следующий запуск:/});
 await clock.focus();
 await expect(page.getByRole('tooltip').filter({hasText:'Следующий запуск:'})).toBeVisible();
 await page.keyboard.press('Escape');
 await row.getByRole('button',{name:'Другие действия · '+source.name}).click();
 await expect(row.getByRole('button',{name:'Изменить',exact:true})).toBeVisible();
 await row.getByRole('button',{name:'Изменить',exact:true}).click();
 await expect(page).toHaveURL(/#\/sources\/fixture-source\/edit$/);
 await expect(page.locator('.dashboard h1')).toHaveCount(1);
});
test('job row has no visible standalone run or edit buttons',async({page})=>{
 await fixture(page);
 await page.goto('/#/jobs');
 await expect(page.getByText(job.name,{exact:true})).toBeVisible();
 await expect(page.getByRole('button',{name:'Запустить сейчас'})).not.toBeVisible();
 await expect(page.getByRole('button',{name:'Изменить',exact:true})).not.toBeVisible();
 await page.getByRole('button',{name:'Другие действия · '+job.name}).click();
 await expect(page.getByRole('button',{name:'Запустить сейчас'})).toBeVisible();
 await expect(page.getByRole('button',{name:'Изменить',exact:true}).locator('svg')).toHaveCount(1);
});

test('run errors open saved diagnostic details without inventing log output',async({page})=>{
 await fixture(page,{failedRuns:[{id:'run-1',task_id:job.id,state:'failed',started_at:'2026-12-11T12:00:00Z',finished_at:'2026-12-11T12:01:00Z',failure_code:'source_permission_denied',failure_stage:'capturing',failure_detail:'Проверьте права.\nSMB NTSTATUS: 0xC0000022',attempt:1,operation_id:'op-1'}]});
 await page.goto('/#/runs');
 await page.getByRole('button',{name:'Подробности ошибки'}).click();
 const dialog=page.getByRole('dialog',{name:'Подробности ошибки'});
 await expect(dialog).toContainText('SMB NTSTATUS: 0xC0000022');
 await expect(dialog).toContainText('op-1');
 await page.keyboard.press('Escape');
 await expect(dialog).not.toBeVisible();
});

test('audit renders names, result, old metadata and details; filters by user',async({page})=>{
 await fixture(page,{role:'auditor',auditEvents:[{id:2,at:'2026-12-11T12:00:00Z',actor:'opaque-user-123',action:'source.access_checked',resource:'opaque-source-456',details:{version:1,actor_name:'operator',actor_role:'administrator',object_kind:'source',object_name:'Обмен',result:'failed',status_code:'auth_failed'}},{id:1,at:'2026-12-10T12:00:00Z',actor:'old-id',action:'auth.login',resource:'session',details:{actor_name:'old-user',actor_role:'viewer',object_kind:'session',result:'success'}}]});
 await page.goto('/#/audit');
 await expect(page.getByRole('cell',{name:'Обмен Источник',exact:true})).toBeVisible();
 await expect(page.getByRole('cell',{name:'Проверено подключение',exact:true})).toBeVisible();
 await expect(page.getByRole('cell',{name:'Ошибка',exact:true})).toBeVisible();
 await expect(page.getByText('opaque-user-123',{exact:true})).not.toBeVisible();
 await page.getByPlaceholder('Имя или ID').fill('operator');
 await expect(page.getByText('old-user',{exact:true})).not.toBeVisible();
 await page.getByRole('button',{name:'Подробности события'}).click();
 const d=page.getByRole('dialog',{name:'Подробности события'});
 await expect(d).toContainText('opaque-source-456');await expect(d).toContainText('Ошибка входа');
 await page.keyboard.press('Escape');
 await expect(d).not.toBeVisible();
});

test('long filename failure has a specific label and safe path details',async({page})=>{
 const name='я'.repeat(127)+'.pdf';
 await fixture(page,{failedRuns:[{id:'run-long',task_id:job.id,state:'failed',started_at:'2026-12-11T12:00:00Z',finished_at:'2026-12-11T12:01:00Z',failure_code:'source_name_too_long',failure_stage:'capturing',failure_detail:'Путь источника: '+name+'; errno: 36; Чтение источника: файлов 120, байт 123456',attempt:1,operation_id:'op-long'}]});
 await page.goto('/#/runs');
 await expect(page.getByText('Имя или путь слишком длинные',{exact:true})).toBeVisible();
 await page.getByRole('button',{name:'Подробности ошибки'}).click();
 const d=page.getByRole('dialog',{name:'Подробности ошибки'});
 await expect(d).toContainText(name);
 await expect(d).toContainText('errno: 36');
 await expect(d).toContainText('op-long');
 await expect(d).toContainText('байт 123456');
});

test('retention policy has dedicated route, exact preview, explicit enable and confirmation',async({page})=>{
 await fixture(page);
 await page.goto('/#/jobs');
 await page.getByRole('button',{name:'Другие действия · '+job.name}).click();
 await page.getByRole('button',{name:'Политика хранения',exact:true}).click();
 await expect(page).toHaveURL(/#\/jobs\/fixture-job\/retention$/);
 await expect(page.getByRole('heading',{level:1,name:'Политика хранения',exact:true})).toBeVisible();
 await expect(page.getByText('Режим без удаления: все снимки сохраняются независимо от значений ниже.')).toBeVisible();
 await expect(page.getByText(/Актуальная последняя успешно проверенная копия сохраняется всегда и не расходует квоты/)).toBeVisible();
 await expect(page.getByRole('button',{name:'Запустить ротацию сейчас'})).toBeDisabled();
 await page.getByLabel('Явно включить удаление по политике хранения').check();
 await page.getByLabel('Дополнительных последних снимков').fill('1');
 await page.getByRole('button',{name:'Предпросмотр',exact:true}).click();
 await expect(page.getByText('Будут удалены')).toBeVisible();
 await expect(page.getByText('fixture-old-snapshot',{exact:true})).toBeVisible();
 await expect(page.getByText('Принадлежность заданию не подтверждена (старый или восстановленный снимок) — снимок сохранён')).toBeVisible();
 await page.getByText('Снимки, которые останутся (1)').click();
 await expect(page.getByText('Актуальная последняя успешно проверенная копия',{exact:true})).toBeVisible();
 await expect(page.getByText('Снимок закреплён',{exact:true})).toBeVisible();
 await page.getByRole('button',{name:'Сохранить политику'}).click();
 await expect(page.getByRole('status').filter({hasText:'Политика сохранена'})).toBeVisible();
 await expect(page.getByRole('button',{name:'Запустить ротацию сейчас'})).toBeEnabled();
 page.once('dialog',d=>d.dismiss());
 await page.getByRole('button',{name:'Запустить ротацию сейчас'}).click();
 await expect(page.getByText('Ротация ещё не запускалась.')).toBeVisible();
 let confirmText='';
 page.once('dialog',d=>{confirmText=d.message();d.accept();});
 await page.getByRole('button',{name:'Запустить ротацию сейчас'}).click();
 await expect(page.getByRole('status').filter({hasText:'Ротация поставлена в очередь'})).toBeVisible();
 expect(confirmText).toContain('автоматически поставит prune');
 await expect(page.getByText('В очереди',{exact:true})).toBeVisible();
 await page.getByText('Точные снимки (1)').click();
 await expect(page.getByText('fixture-old-snapshot',{exact:true}).last()).toBeVisible();
 await page.getByRole('navigation',{name:'Хлебные крошки'}).getByRole('link',{name:'Задания'}).click();
 await expect(page).toHaveURL(/#\/jobs$/);
});

test('snapshot pin protects copies and is addressable from history',async({page})=>{
 await fixture(page);
 await page.goto('/#/history');
 await page.getByRole('button',{name:'Закрепить снимок fixture-snapshot'}).click();
 await expect(page.getByRole('button',{name:'Открепить снимок fixture-snapshot'})).toBeVisible();
 await expect(page.getByText('Закреплён',{exact:true})).toBeVisible();
});

test('non-admin cannot open retention policy route',async({page})=>{
 await fixture(page,{role:'backup_operator'});
 await page.goto('/#/jobs/fixture-job/retention');
 await expect(page.getByRole('heading',{name:'Нет доступа'})).toBeVisible();
});

test('storage maintenance explains automatic prune and exposes manual confirmed prune',async({page})=>{
 await fixture(page);
 await page.goto('/#/storages/primary/checks');
 await expect(page.getByRole('heading',{name:'Проверки · Тестовое хранилище'})).toBeVisible();
 await expect(page.getByText(/BackupHub автоматически ставит его после ротации/)).toBeVisible();
 await expect(page.getByText('Prune ещё не запускался.')).toBeVisible();
 page.once('dialog',d=>d.dismiss());
 await page.getByRole('button',{name:'Запустить prune'}).click();
 await expect(page.getByText('Prune ещё не запускался.')).toBeVisible();
 page.once('dialog',d=>d.accept());
 await page.getByRole('button',{name:'Запустить prune'}).click();
 await expect(page.getByRole('status').filter({hasText:'Prune поставлен в очередь'})).toBeVisible();
 await expect(page.getByText('В очереди',{exact:true})).toBeVisible();
});

test('retention policy shows running conflict returned by API',async({page})=>{
 const state=await fixture(page);
 state.conflictRetention();
 await page.goto('/#/jobs/fixture-job/retention');
 await expect(page.getByLabel('Явно включить удаление по политике хранения')).not.toBeChecked();
 await page.getByLabel('Явно включить удаление по политике хранения').check();
 await page.getByLabel('Дополнительных последних снимков').fill('1');
 await page.getByRole('button',{name:'Сохранить политику'}).click();
 await expect(page.getByRole('alert')).toContainText('ротация хранения выполняется');
});

test('unified execution journal supports filters, sorting, pagination and state persistence',async({page})=>{
 const journalItems=[];
 const baseTime=Date.parse('2026-12-01T10:00:00Z');
 for(let i=0;i<30;i++){
  journalItems.push({id:'backup-'+i,type:'backup',kind:'backup',state:'passed',trigger:i%2?'scheduled':'manual',
   job_id:job.id,job_name:job.name,source_id:source.id,source_name:source.name,repository_id:'primary',repository_name:storage.name,
   created_at:new Date(baseTime+i*3600000).toISOString(),started_at:new Date(baseTime+i*3600000).toISOString(),
   finished_at:new Date(baseTime+i*3600000+i*1000).toISOString(),duration_ms:i*1000,attempts:1,
   reported_blobs:null,reported_size:null,prune_reported_blobs:null,prune_reported_size:null});
 }
 journalItems.push({id:'retention-1',type:'retention',kind:'retention',state:'passed',trigger:'manual',
  job_id:job.id,job_name:job.name,source_id:source.id,source_name:source.name,repository_id:'primary',repository_name:storage.name,
  created_at:'2026-12-20T10:00:00Z',started_at:'2026-12-20T10:00:00Z',finished_at:'2026-12-20T10:00:02Z',duration_ms:2000,
  planned_delete:2,deleted_count:2,not_deleted:0,skipped_count:0,failed_count:0,
  items:[{snapshot_id:'fixture-old-snapshot',state:'done'},{snapshot_id:'fixture-older-snapshot',state:'done'}],
  prune_run_id:'prune-auto',prune_state:'passed',prune_reported_blobs:3,prune_reported_size:'1.250 MiB',prune_attempts:1,
  detail:'Удалено снимков: 2 из запланированных 2 (не удалено: 0).',reported_blobs:null,reported_size:null});
 journalItems.push({id:'prune-auto',type:'prune',kind:'prune',state:'passed',trigger:'manual',origin:'retention',
  repository_id:'primary',repository_name:storage.name,created_at:'2026-12-20T10:00:02Z',started_at:'2026-12-20T10:00:02Z',
  finished_at:'2026-12-20T10:00:05Z',duration_ms:3000,
  retention_run_id:'retention-1',retention_job_id:job.id,reported_blobs:3,reported_size:'1.250 MiB',prune_reported_blobs:null,prune_reported_size:null,
  detail:'Restic prune завершён без ошибок. Restic prune: обработано 3 блобов / 1.250 MiB — логический объём данных, обработанных prune; это не гарантирует освобождение места на диске.'});
 journalItems.push({id:'check-1',type:'check',kind:'data',state:'failed',trigger:'scheduled',
  repository_id:'primary',repository_name:storage.name,created_at:'2026-12-20T11:00:00Z',started_at:'2026-12-20T11:00:00Z',
  finished_at:'2026-12-20T11:00:04Z',duration_ms:4000,failure_reason:'Restic обнаружил повреждение репозитория.',
  detail:'Restic обнаружил повреждение репозитория.',reported_blobs:null,reported_size:null,prune_reported_blobs:null,prune_reported_size:null});
 journalItems.push({id:'restore-1',type:'restore',kind:'restore',state:'passed',trigger:'manual',
  source_id:source.id,source_name:source.name,repository_id:'primary',repository_name:storage.name,
  created_at:'2026-12-20T12:00:00Z',started_at:'2026-12-20T12:00:00Z',finished_at:'2026-12-20T12:00:01Z',duration_ms:1000,
  snapshot_id:'fixture-snapshot',snapshot_available:true,selection:'report.txt',files:2,bytes:1234,
  detail:'Восстановлено файлов: 2; байт: 1234.',reported_blobs:null,reported_size:null,prune_reported_blobs:null,prune_reported_size:null});
 journalItems.push({id:'backup-wait',type:'backup',kind:'backup',state:'waiting',trigger:'manual',
  job_id:job.id,job_name:job.name,source_id:source.id,source_name:source.name,repository_id:'primary',repository_name:storage.name,
  created_at:'2026-12-20T13:00:00Z',started_at:'2026-12-20T13:00:00Z',next_attempt_at:'2026-12-20T13:15:00Z',attempts:1,
  retry_pending:true,notes:'Автоматически снята устаревшая блокировка Restic: процесс Restic на этом узле не запущен.',
  reported_blobs:null,reported_size:null,prune_reported_blobs:null,prune_reported_size:null});
 await fixture(page,{journalItems});
 await page.goto('/#/runs');
 await expect(page.getByRole('heading',{level:1,name:'Журнал выполнения'})).toBeVisible();
 await expect(page.getByText('1–25 из 35')).toBeVisible();
 await expect(page.locator('tbody tr')).toHaveCount(25);
 await page.getByRole('button',{name:'Далее'}).click();
 await expect(page.getByText('26–35 из 35')).toBeVisible();
 await expect(page.locator('tbody tr')).toHaveCount(10);
 await page.getByRole('button',{name:'Назад'}).click();
 await expect(page.getByText('1–25 из 35')).toBeVisible();

 await page.getByLabel('Тип операции',{exact:true}).selectOption('retention');
 await expect(page.locator('tbody tr')).toHaveCount(1);
 await expect(page.getByText('Запланировано: 2 · удалено: 2 · не удалено: 0')).toBeVisible();
 await page.getByText('Точные снимки (2)').click();
 await expect(page.getByText('fixture-old-snapshot',{exact:true})).toBeVisible();
 await expect(page.getByRole('button',{name:'Проверки хранилища'})).toBeVisible();
 await expect(page.locator('.linked-maintenance')).toContainText('завершён');
 await expect(page.locator('.linked-maintenance')).toContainText('Restic prune: обработано 3 блобов / 1.250 MiB');

 await page.getByLabel('Тип операции',{exact:true}).selectOption('prune');
 await expect(page.locator('tbody tr')).toHaveCount(1);
 await expect(page.getByText('Автоматически после ротации',{exact:true})).toBeVisible();
 await page.getByRole('button',{name:'Политика хранения'}).click();
 await expect(page).toHaveURL(/#\/jobs\/fixture-job\/retention$/);

 await page.goto('/#/runs');
 await page.getByRole('button',{name:'Сбросить'}).click();
 await page.getByLabel('Состояние',{exact:true}).selectOption('failed');
 await expect(page.locator('tbody tr')).toHaveCount(1);
 await expect(page.getByText('Проверка всех данных',{exact:true})).toBeVisible();
 await expect(page.getByText('Restic обнаружил повреждение репозитория.')).toBeVisible();
 await page.getByRole('button',{name:'Сбросить'}).click();

 await page.getByLabel('Состояние',{exact:true}).selectOption('waiting');
 await expect(page.locator('tbody tr')).toHaveCount(1);
 await page.getByText('Ожидания, повторы и unlock').click();
 await expect(page.getByText(/Автоматически снята устаревшая блокировка Restic/)).toBeVisible();
 await page.getByRole('button',{name:'Сбросить'}).click();

 await page.getByLabel('Сортировка',{exact:true}).selectOption('time_asc');
 await expect(page.locator('tbody tr').first()).toContainText('Копирование');
 await page.getByLabel('Тип операции',{exact:true}).selectOption('retention');
 await expect(page.locator('tbody tr')).toHaveCount(1);
 await page.getByRole('link',{name:'Обзор',exact:true}).click();
 await expect(page).toHaveURL(/#\/overview$/);
 await page.goBack();
 await expect(page).toHaveURL(/#\/runs$/);
 await expect(page.getByLabel('Тип операции',{exact:true})).toHaveValue('retention');
 await expect(page.getByLabel('Сортировка',{exact:true})).toHaveValue('time_asc');
 await expect(page.locator('tbody tr')).toHaveCount(1);
});


test('journal keeps historical metadata, deleted snapshot history and separate retry rows',async({page})=>{
 const historical={job_id:'deleted-job',job_name:'Historical job',source_id:'deleted-source',source_name:'Historical source',repository_id:'primary',repository_name:'Historical storage'};
 const items=[
  {id:'hist-backup',type:'backup',kind:'backup',state:'passed',trigger:'manual',...historical,
   created_at:'2026-12-18T10:00:00Z',started_at:'2026-12-18T10:00:00Z',finished_at:'2026-12-18T10:01:00Z',duration_ms:60000,
   snapshot_id:'deleted-snapshot',snapshot_available:false,attempts:1,reported_blobs:null,reported_size:null,prune_reported_blobs:null,prune_reported_size:null},
  {id:'hist-restore',type:'restore',kind:'restore',state:'passed',trigger:'manual',...historical,
   created_at:'2026-12-18T11:00:00Z',started_at:'2026-12-18T11:00:00Z',finished_at:'2026-12-18T11:00:01Z',duration_ms:1000,
   snapshot_id:'deleted-snapshot',snapshot_available:false,selection:'proof.txt',files:1,bytes:20,
   detail:'Размеры и SHA-256 файлов совпали.',reported_blobs:null,reported_size:null,prune_reported_blobs:null,prune_reported_size:null},
  {id:'hist-prune',type:'prune',kind:'prune',state:'passed',trigger:'manual',origin:'retention',...historical,
   created_at:'2026-12-18T12:00:00Z',started_at:'2026-12-18T12:00:00Z',finished_at:'2026-12-18T12:00:02Z',duration_ms:2000,
   reported_blobs:1,reported_size:'1.000 KiB',prune_reported_blobs:null,prune_reported_size:null,
   retention_run_id:'old-run',retention_job_id:'deleted-job',detail:'Restic prune завершён без ошибок.'},
  {id:'retry-run-1',type:'backup',kind:'backup',state:'failed',trigger:'manual',operation_id:'retry-op',
   job_id:job.id,job_name:job.name,source_id:source.id,source_name:source.name,repository_id:'primary',repository_name:storage.name,
   created_at:'2099-01-01T00:00:00Z',started_at:'2099-01-01T00:00:00Z',finished_at:'2099-01-01T00:00:05Z',duration_ms:5000,
   attempts:1,failure_code:'source_unavailable',failure_reason:'Источник временно недоступен.',
   reported_blobs:null,reported_size:null,prune_reported_blobs:null,prune_reported_size:null},
  {id:'waiting:retry-op',type:'backup',kind:'backup',state:'waiting',trigger:'manual',operation_id:'retry-op',
   job_id:job.id,job_name:job.name,source_id:source.id,source_name:source.name,repository_id:'primary',repository_name:storage.name,
   created_at:'2099-01-01T00:00:05Z',started_at:'2099-01-01T00:00:05Z',next_attempt_at:'2099-01-01T00:01:05Z',
   attempts:1,retry_pending:true,detail:'Ожидает следующую попытку после ошибки.',
   reported_blobs:null,reported_size:null,prune_reported_blobs:null,prune_reported_size:null}
 ];
 await fixture(page,{journalItems:items});
 await page.goto('/#/runs');
 await expect(page.getByText('1–5 из 5')).toBeVisible();
 const historicalRow=page.locator('tbody tr').filter({hasText:'deleted-snap'}).first();
 await expect(historicalRow).toContainText('Historical job');
 await expect(historicalRow).toContainText('Historical source');
 await expect(historicalRow).toContainText('Historical storage');
 await expect(historicalRow).toContainText('отсутствует в текущем каталоге');
 await expect(historicalRow.getByRole('button',{name:'Открыть снимок'})).toHaveCount(0);
 const pruneRow=page.locator('tbody tr').filter({hasText:'Restic prune: обработано 1 блобов / 1.000 KiB'});
 await expect(pruneRow).toContainText('Historical job');
 await expect(pruneRow.getByRole('button',{name:'Политика хранения'})).toHaveCount(0);
 await expect(pruneRow).toContainText('deleted-job');
 await page.getByLabel('Состояние',{exact:true}).selectOption('failed');
 await expect(page.locator('tbody tr')).toHaveCount(1);
 await expect(page.locator('tbody').getByText('Ошибка',{exact:true})).toBeVisible();
 await expect(page.locator('tbody').getByText('Источник отсутствует или скрыт ограничениями службы')).toBeVisible();
 await expect(page.locator('tbody').getByText('Ожидает',{exact:true})).toHaveCount(0);
 await page.getByLabel('Состояние',{exact:true}).selectOption('waiting');
 await expect(page.locator('tbody tr')).toHaveCount(1);
 await expect(page.locator('tbody').getByText('Ожидает',{exact:true})).toBeVisible();
 await expect(page.locator('tbody').getByText('Повтор',{exact:false}).first()).toBeVisible();
 await expect(page.locator('tbody').getByText('Ошибка',{exact:true})).toHaveCount(0);
});


test('job list and details show live phase progress with reliable total, speed and ETA',async({page})=>{
 const now=new Date().toISOString();
 const started=new Date(Date.parse(now)-30000).toISOString();
 const progress={
  version:1,phase:'restic',source_kind:'sftp',transport:'staging',updated_at:now,
  phases:[
   {key:'prepare',state:'done',started_at:started,finished_at:started,detail:'Подключение к SFTP'},
   {key:'read',state:'done',started_at:started,finished_at:started,bytes:52428800,files:120,last_progress_at:started,current_path:'images/photo.jpg'},
   {key:'restic',state:'running',bytes:5000000,files:10,total_bytes:10000000,total_files:20,percent:0.5,speed_bps:1048576,eta_seconds:5,current_path:'very/long/source/path/'+('segment/'.repeat(30))+'file.bin',last_progress_at:now},
   {key:'verify',state:'pending'},{key:'publish',state:'pending'}
  ]
 };
 const runningRun={id:'run-live',task_id:job.id,state:'capturing',started_at:now,operation_id:'op-live',attempt:1,progress};
 await fixture(page,{runningJob:true,jobProgress:progress,failedRuns:[runningRun]});
 await page.goto('/#/jobs');
 const row=page.locator('tbody tr').filter({hasText:job.name});
 await expect(row).toContainText('Запись в Restic');
 await expect(row).toContainText('4,8 МиБ из 9,5 МиБ');
 await expect(row).toContainText('1 МиБ/с');
 await expect(row).toContainText('осталось ~5 с');
 await expect(row).toContainText('50%');
 await expect(row.locator('progress')).toHaveAttribute('value','5000000');
 await expect(row.getByText('Прогресс:',{exact:false})).toBeVisible();
 await row.getByRole('button',{name:'Подробнее о ходе · '+job.name}).click();
 const dialog=page.getByRole('dialog',{name:/Ход выполнения/});
 await expect(dialog).toBeVisible();
 for(const label of ['Подключение и подготовка','Получение данных','Запись в Restic','Проверка данных','Публикация'])await expect(dialog.getByText(label,{exact:true})).toBeVisible();
 await expect(dialog).toContainText('Получено по SFTP: 50 МиБ · файлов: 120');
 await expect(dialog).toContainText('very/long/source/path/');
 await expect(dialog).toContainText('осталось ~5 с');
 await page.keyboard.press('Escape');
 await expect(dialog).not.toBeVisible();
});

test('indeterminate staging progress shows bytes, files, speed, path and last progress without invented ETA',async({page})=>{
 const now=new Date().toISOString();
 const longPath='архив/'+('очень-длинный-путь/'.repeat(20))+'файл.pdf';
 const progress={
  version:1,phase:'read',source_kind:'sftp',transport:'staging',updated_at:now,
  phases:[
   {key:'prepare',state:'done'},{key:'read',state:'running',bytes:1048576,files:2,speed_bps:524288,current_path:longPath,last_progress_at:now},
   {key:'restic',state:'pending'},{key:'verify',state:'pending'},{key:'publish',state:'pending'}
  ]
 };
 const runningRun={id:'run-read',task_id:job.id,state:'capturing',started_at:now,operation_id:'op-read',attempt:1,progress};
 await fixture(page,{runningJob:true,jobProgress:progress,failedRuns:[runningRun]});
 await page.setViewportSize({width:390,height:844});
 await page.goto('/#/jobs');
 const row=page.locator('tbody tr').filter({hasText:job.name});
 await expect(row).toContainText('Получение данных');
 await expect(row).toContainText('Получено по SFTP: 1 МиБ');
 await expect(row).toContainText('файлов: 2');
 await expect(row).toContainText('512 КиБ/с');
 await expect(row).not.toContainText('осталось');
 const bar=row.locator('progress').first();
 await expect(bar).not.toHaveAttribute('value');
 await row.getByRole('button',{name:'Подробнее о ходе · '+job.name}).click();
 const dialog=page.getByRole('dialog',{name:/Ход выполнения/});
 await expect(dialog).toContainText(longPath);
 await expect(dialog).toContainText('Прогресс:');
 await expect(dialog).not.toContainText('осталось');
 expect(await page.evaluate(()=>document.documentElement.scrollWidth)).toBeLessThanOrEqual(391);
 await page.keyboard.press('Escape');
});

test('journal shows live run progress and final separate read/restic/new-data counters',async({page})=>{
 const now=new Date().toISOString();
 const runningProgress={
  version:1,phase:'verify',source_kind:'smb',transport:'staging',updated_at:now,
  phases:[
   {key:'prepare',state:'done',started_at:now,finished_at:now},
   {key:'read',state:'done',bytes:8388608,files:4,last_progress_at:now},
   {key:'restic',state:'done',bytes:8388608,files:4,total_bytes:8388608,total_files:4,percent:1,last_progress_at:now},
   {key:'verify',state:'running',bytes:100,files:2,total_bytes:1000,total_files:4,percent:0.1,speed_bps:50,current_path:'doc/file.txt',last_progress_at:now},
   {key:'publish',state:'pending'}
  ]
 };
 const finalProgress={
  version:1,phase:'',source_kind:'local',transport:'local',updated_at:now,final:true,outcome:'completed',
  new_data_bytes:2097152,new_data_packed_bytes:524288,files_new:3,files_changed:1,files_unmodified:9,
  phases:[
   {key:'prepare',state:'done',started_at:now,finished_at:now},
   {key:'read',state:'skipped',detail:'Локальный каталог читает Restic',finished_at:now},
   {key:'restic',state:'done',started_at:now,finished_at:now,bytes:8388608,files:4},
   {key:'verify',state:'done',started_at:now,finished_at:now,bytes:8388608,files:4,total_bytes:8388608,total_files:4,percent:1},
   {key:'publish',state:'done',started_at:now,finished_at:now}
  ]
 };
 const runs=[
  {id:'run-verify',task_id:job.id,state:'verifying',started_at:now,operation_id:'op-verify',attempt:1,progress:runningProgress},
  {id:'run-done',task_id:job.id,state:'completed',started_at:new Date(Date.parse(now)-60000).toISOString(),finished_at:now,operation_id:'op-done',attempt:1,progress:finalProgress}
 ];
 await fixture(page,{failedRuns:runs});
 await page.goto('/#/runs');
 await expect(page.getByText('Проверка данных',{exact:true}).first()).toBeVisible();
 const runningRow=page.locator('tbody tr').filter({hasText:'doc/file.txt'}).first();
 await expect(runningRow).toContainText('Проверка данных');
 await expect(runningRow).toContainText('10%');
 await expect(runningRow).toContainText('100 Б из');
 const finalRow=page.locator('tbody tr').filter({hasText:'Успешно'}).first();
 await expect(finalRow).toContainText('Успешно');
 await expect(finalRow).toContainText('Restic: 8 МиБ · файлов: 4');
 await expect(finalRow).toContainText('в репозиторий: 2 МиБ');
 await finalRow.getByText('Этапы и итоги попытки').click();
 await expect(finalRow).toContainText('Добавлено новых данных в репозиторий: 2 МиБ');
 await expect(finalRow).toContainText('Объём новых данных в пакетах (со сжатием): 512 КиБ');
 await expect(finalRow).toContainText('Файлы Restic: новых 3 · изменённых 1 · без изменений 9');
});

test('stalled progress hides speed and ETA, and final phases do not show remaining time',async({page})=>{
 const old=new Date(Date.now()-30000).toISOString();
 const now=new Date().toISOString();
 const stalled={
  version:1,phase:'restic',source_kind:'sftp',transport:'direct',updated_at:now,
  phases:[
   {key:'prepare',state:'done'},{key:'read',state:'skipped',detail:'Прямое чтение выполняет Restic'},
   {key:'restic',state:'running',bytes:4000,files:4,total_bytes:10000,total_files:10,percent:0.4,speed_bps:0,current_path:'photos/current.jpg',last_progress_at:old},
   {key:'verify',state:'pending'},{key:'publish',state:'pending'}
  ]
 };
 const failedFinal={
  version:1,phase:'',source_kind:'local',transport:'local',updated_at:now,final:true,outcome:'failed',
  phases:[
   {key:'prepare',state:'done'},{key:'read',state:'skipped'},
   {key:'restic',state:'failed',bytes:4000,files:4,total_bytes:10000,total_files:10,percent:0.4,speed_bps:800,eta_seconds:8,current_path:'photos/current.jpg',last_progress_at:old},
   {key:'verify',state:'pending'},{key:'publish',state:'pending'}
  ]
 };
 const runs=[
  {id:'run-stalled',task_id:job.id,state:'capturing',started_at:now,operation_id:'op-stalled',attempt:1,progress:stalled},
  {id:'run-final-failed',task_id:job.id,state:'failed',started_at:old,finished_at:now,failure_code:'network_unavailable',failure_detail:'Соединение прервано.',operation_id:'op-final',attempt:1,progress:failedFinal}
 ];
 await fixture(page,{runningJob:true,jobProgress:stalled,failedRuns:runs});
 await page.goto('/#/jobs');
 const row=page.locator('tbody tr').filter({hasText:job.name});
 await expect(row).toContainText('Нет прогресса');
 await expect(row).not.toContainText('осталось');
 await expect(row).not.toContainText('Б/с');
 await page.goto('/#/runs');
 const finalRow=page.locator('tbody tr').filter({hasText:'op-final'}).first();
 await expect(finalRow).toContainText('Ошибка');
 await finalRow.getByText('Этапы и итоги попытки').click();
 await expect(finalRow).not.toContainText('осталось ~');
 await expect(finalRow).not.toContainText('Б/с');
});
