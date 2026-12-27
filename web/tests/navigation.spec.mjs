import {test,expect} from '@playwright/test';
const source={id:'fixture-source',name:'Тестовый источник',kind:'sftp',host:'fixture.invalid',share:'',path:'/data',username:'fixture',database:'',capture_mode:'mount_incremental',full_interval_days:7,access_status:'ok'};
const job={id:'fixture-job',name:'Тестовое задание',source_id:source.id,source_name:source.name,repository_id:'primary',schedule:{mode:'daily',hour:2,minute:0,timezone:'UTC',first_run:'2099-01-01T02:00',days_of_week:'',interval_value:0,interval_unit:''},enabled:true,next_run:'2099-01-01T02:00:00Z',running:false,manual_queued:false,retry_count:3,retry_interval_minutes:30};
const snapshot={id:'fixture-snapshot',source_id:source.id,source_name:source.name,repository_id:'primary',kind:'sftp',created_at:'2026-12-11T12:00:00Z',verification:'data_sha256_verified',fidelity:'basic_metadata',consistency:'metadata_incremental',can_test_restore:false,restore_check:{state:'not_run'}};
const storage={id:'primary',name:'Тестовое хранилище',path:'/backup/test',status:'available',free_bytes:1000000000,password_mode:'password',metadata_check:{state:'not_run'},data_check:{state:'not_run'}};
async function fixture(page,{role='administrator',offline=false,failCheck=false,failedRuns=[],auditEvents=[]}={}){
 let sources=[{...source}],jobs=[{...job}],created=0,restored=[],pinned=false,retentionConflict=false;
 const oldSnapshotId='fixture-old-snapshot';
 const oldSnapshot={...snapshot,id:oldSnapshotId,created_at:'2026-11-01T12:00:00Z'};
 let retentionPolicy={enabled:false,keep_last:0,daily_days:0,weekly_weeks:0,monthly_months:0,yearly_years:0,min_age_days:0,timezone:'UTC',schedule_interval_hours:0};
 let retentionRuns=[],pruneRuns=[];
 function retentionPreview(policy){return {policy:{...policy},keep:[{snapshot_id:snapshot.id,committed_at:snapshot.created_at,verification:snapshot.verification,pinned,action:'keep',reason:policy.enabled?'Последний проверенный снимок':'Режим без удаления: снимок сохраняется'}],delete:policy.enabled?[{snapshot_id:oldSnapshot.id,committed_at:oldSnapshot.created_at,verification:oldSnapshot.verification,pinned:false,action:'delete',reason:'Удаляется по политике хранения'}]:[],excluded:[{snapshot_id:'fixture-legacy-snapshot',committed_at:'2026-10-01T12:00:00Z',verification:snapshot.verification,pinned:false,action:'exclude',reason:'Принадлежность заданию не подтверждена (старый или восстановленный снимок) — снимок сохранён'}],excluded_other_jobs:0};}
 function retentionStatus(){return {job_id:job.id,policy:{...retentionPolicy},preview:retentionPreview(retentionPolicy),runs:retentionRuns,next_run:retentionPolicy.enabled&&retentionPolicy.schedule_interval_hours>0?'2099-01-01T01:00:00Z':undefined};}
 const routes={
 '/setup/status':{setup_required:false},'/auth/me':{id:'fixture',username:'fixture',role},
 '/health':{service:'running',version:'0.7.4',build_commit:'fixture-build',backups_available:true,timestamp:'2026-12-14T12:00:00Z'},
 '/system/identity':{instance_uuid:'fixture',schema_version:16,production_ready:false},'/audit':{events:auditEvents},
 '/backup/storages':{storages:[{...storage,status:offline?'unavailable':'available'}]},
 '/backup/snapshot-summary':{sources:[{source_id:source.id,count:1,latest:snapshot}]},
 '/backup/runs':{runs:failedRuns},'/backup/snapshots':{snapshots:[snapshot],total:1},'/backup/snapshots/fixture-snapshot':snapshot,
 '/backup/snapshots/fixture-snapshot/files':{files:[{path:'report.txt',name:'report.txt',type:'file',size:10,modified:'2026-12-11T12:00:00Z'}],directory:'.',has_more:false,offset:0,limit:120},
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
 await expect(page.locator('.app-footer')).toContainText('v0.7.4');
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
 await expect(page.getByRole('button',{name:'Запустить ротацию сейчас'})).toBeDisabled();
 await page.getByLabel('Явно включить удаление по политике хранения').check();
 await page.getByLabel('Хранить последних снимков').fill('1');
 await page.getByRole('button',{name:'Предпросмотр',exact:true}).click();
 await expect(page.getByText('Будут удалены')).toBeVisible();
 await expect(page.getByText('fixture-old-snapshot',{exact:true})).toBeVisible();
 await expect(page.getByText('Принадлежность заданию не подтверждена (старый или восстановленный снимок) — снимок сохранён')).toBeVisible();
 await page.getByRole('button',{name:'Сохранить политику'}).click();
 await expect(page.getByRole('status').filter({hasText:'Политика сохранена'})).toBeVisible();
 await expect(page.getByRole('button',{name:'Запустить ротацию сейчас'})).toBeEnabled();
 page.once('dialog',d=>d.dismiss());
 await page.getByRole('button',{name:'Запустить ротацию сейчас'}).click();
 await expect(page.getByText('Ротация ещё не запускалась.')).toBeVisible();
 page.once('dialog',d=>d.accept());
 await page.getByRole('button',{name:'Запустить ротацию сейчас'}).click();
 await expect(page.getByRole('status').filter({hasText:'Ротация поставлена в очередь'})).toBeVisible();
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

test('storage maintenance exposes separate confirmed prune',async({page})=>{
 await fixture(page);
 await page.goto('/#/storages/primary/checks');
 await expect(page.getByRole('heading',{name:'Проверки · Тестовое хранилище'})).toBeVisible();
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
 await page.getByLabel('Хранить последних снимков').fill('1');
 await page.getByRole('button',{name:'Сохранить политику'}).click();
 await expect(page.getByRole('alert')).toContainText('ротация хранения выполняется');
});
