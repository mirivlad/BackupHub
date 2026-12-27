<script lang="ts">
 import {onMount,tick,untrack} from 'svelte';
 import {viewState,listState,type Route,type Navigate,type SourceTab,type Section as AppSection} from './navigation';
 import StoragePane from './StoragePane.svelte';
 import RetentionPane from './RetentionPane.svelte';
 import ActionMenu from './ActionMenu.svelte';
 import NavIcon from './NavIcon.svelte';
 import StatusHint from './StatusHint.svelte';
 import CronRuleEditor from './CronRuleEditor.svelte';
 import SnapshotBrowser from './SnapshotBrowser.svelte';
 import {formatDuration} from './duration';
 import {checkDate,restoreCheckLabel,checkTone,type CheckStatus} from './verification';
 type Section='overview'|'jobs'|'sources'|'storages'|'history'|'runs';
 type Source={id:string;name:string;kind:string;host:string;share:string;path:string;username:string;domain?:string;database:string;access_status?:string;access_hint?:string;access_checked_at?:string;auth_method?:string;host_key_fingerprint?:string;capture_mode?:string;full_interval_days?:number;smb_dialect?:string;last_smb_dialect?:string;};
 type Storage={id:string;name:string;path:string;free_bytes:number;status:string;password_mode:string};
 type Profile={mode:'interval'|'daily'|'weekly'|'cron';interval_value:number;interval_unit:string;days_of_week:string;hour:number;minute:number;timezone:string;first_run:string;cron_expression?:string};
 type Job={id:string;name:string;source_id:string;source_name:string;repository_id:string;schedule:Profile;enabled:boolean;next_run:string;last_copy?:string;copy_due?:string;copy_status?:string;running:boolean;manual_queued:boolean;current_state?:string; retry_count:number; retry_interval_minutes:number; operation_id?:string; attempt?:number; next_retry?:string; wait_reason?:string; reconciling?:boolean; retention_enabled?:boolean};
 type Snapshot={id:string;source_id:string;source_name:string;repository_id:string;kind:string;created_at:string;verification:string;fidelity:string;consistency:string;duration_ms?:number;restore_check:CheckStatus;can_test_restore:boolean;pinned?:boolean;partial_deletion?:boolean};
 type Run={id:string;task_id:string;state:string;started_at:string;finished_at?:string;failure_code?:string;snapshot_id?:string; operation_id?:string; attempt:number; failure_stage?:string; failure_detail?:string; operation_state?:string; operation_failure?:string; next_retry?:string};
 let {route,role,onNavigate,navigatePath,backTo,registerGuard,onPageTitle}:{route:Route;role:string;onNavigate:(section:AppSection)=>void;navigatePath:Navigate;backTo:(fallback?:string,force?:boolean)=>void;registerGuard:(guard:()=>boolean,dirty:()=>boolean)=>()=>void;onPageTitle:(title:string)=>void}=$props();
 let section=$derived(route.section as Section);
 let editorBaseline=$state('');
 let saving=$state(false);
 let snapshotLoadError=$state('');
 let snapshotRouteRequest=0;
 let routeKey='';
 let jobSearch=$state(listState.jobSearch);
 let jobStatus=$state(listState.jobStatus);
 let jobSourceFilter=$state(listState.jobSourceFilter);
 let jobStorageFilter=$state(listState.jobStorageFilter);
 let sourceSearch=$state(listState.sourceSearch);
 let sourceKindFilter=$state(listState.sourceKindFilter);
 let sourceAccessFilter=$state(listState.sourceAccessFilter);
 let listOrder=$state(listState.listOrder);
 function nameMatch(value:string,query:string){return value.toLocaleLowerCase('ru').includes(query.trim().toLocaleLowerCase('ru'));}
 function byName<T extends {name:string}>(items:T[]){return [...items].sort((a,b)=>a.name.localeCompare(b.name,'ru',{numeric:true})*(listOrder==='asc'?1:-1));}
 $effect(()=>{Object.assign(listState,{jobSearch,jobStatus,jobSourceFilter,jobStorageFilter,sourceSearch,sourceKindFilter,sourceAccessFilter,listOrder});});
 let storageGuard:()=>boolean=()=>true;
 let storageDirty:()=>boolean=()=>false;
 function setStorageGuard(guard:()=>boolean,dirty:()=>boolean){storageGuard=guard;storageDirty=dirty;return()=>{storageGuard=()=>true;storageDirty=()=>false;};}

 function rememberFilters(){if(!routeKey||editing||activeSnapshot||routeKey.includes('/snapshot/'))return;viewState.set(routeKey,{historySource,repositoryFilter,verificationFilter,dateFrom,dateTo,sortOrder,groupSources,page});}
 function restoreFilters(path:string){const saved=viewState.get(path);if(!saved)return;({historySource,repositoryFilter,verificationFilter,dateFrom,dateTo,sortOrder,groupSources,page}=saved);}
 let editorUnavailable=$state(false);
 function editorValue(){return section==='sources'?JSON.stringify(sourceForm):JSON.stringify({jobForm,scheduleForm,cronExpr});}
 function dirty(){return (editing&&!!editorBaseline&&editorValue()!==editorBaseline)||(section==='storages'&&storageDirty());}
 function canLeave(){if(saving)return false;if(section==='storages')return storageGuard();return !dirty()||window.confirm('Есть несохранённые изменения. Покинуть страницу без сохранения?');}
 function cancelEditor(){backTo('/'+section);}

 let sources=$state<Source[]>([]);
 let storages=$state<Storage[]>([]);
 let jobs=$state<Job[]>([]);
 let visibleJobs=$derived(byName(jobs.filter(j=>nameMatch(j.name+' '+j.source_name,jobSearch)&&(!jobSourceFilter||j.source_id===jobSourceFilter)&&(!jobStorageFilter||j.repository_id===jobStorageFilter)&&(!jobStatus||(jobStatus==='paused'?!j.enabled:jobStatus==='running'?j.running:jobStatus==='retry'?!!j.next_retry:jobStatus==='scheduled'?j.enabled&&!j.running&&!j.next_retry&&!j.manual_queued&&!j.operation_id:!!j.manual_queued||!!j.operation_id)))));
 let visibleSources=$derived(byName(sources.filter(s=>nameMatch(s.name+' '+sourcePath(s),sourceSearch)&&(!sourceKindFilter||s.kind===sourceKindFilter||(sourceKindFilter==='smb'&&s.kind==='smb1'))&&(!sourceAccessFilter||(sourceAccessFilter==='unknown'?!s.access_status:sourceAccessFilter==='error'?!!s.access_status&&s.access_status!=='ok':s.access_status==='ok')))));
 type Summary={source_id:string;count:number;latest:Snapshot};
 type SnapshotPage={snapshots:Snapshot[];total:number};
 let summaries=$state<Summary[]>([]);
 let summaryReady=$state(false);
 let snapshots=$state<Snapshot[]>([]);
 let snapshotTotal=$state(0);
 let sourceID=$state('');
 let sourceTab=$state<'copies'|'jobs'|'runs'|'properties'>('copies');
 let selectedSource=$derived(sources.find(s=>s.id===sourceID));
 let sourceRuns=$state<Run[]>([]);
 let sourceRunsReady=$state(false);
 let sourceRunRequest=0;
 let historySource=$state('');
 let repositoryFilter=$state('');
 let verificationFilter=$state('');
 let dateFrom=$state('');
 let dateTo=$state('');
 let sortOrder=$state('desc');
 let groupSources=$state(false);
 let page=$state(0);
 const pageSize=50;
 let snapshotRequest=0;
 let snapshotLoading=$state(false);
 let snapshotError=$state('');
 let sourceJobs=$derived(jobs.filter(j=>j.source_id===sourceID));
 let totalCopies=$derived(summaries.reduce((n,s)=>n+s.count,0));
 let runs=$state<Run[]>([]);
 let errorRun=$state<Run|null>(null);
 let errorDialog:HTMLDialogElement;
 let copiedError=$state('');
 function showRunError(r:Run){errorRun=r;copiedError='';errorDialog.showModal();}
 function runErrorText(r:Run){return ['Задание: '+(jobs.find(j=>j.id===r.task_id)?.name??r.task_id),'Начало: '+fmt(r.started_at),'Запуск: '+r.id,'Операция: '+(r.operation_id||'—'),'Попытка: '+r.attempt,'Этап: '+(r.failure_stage?stateLabel(r.failure_stage):'—'),'Код: '+(r.failure_code||'—'),'Диагностика: '+(r.failure_detail||'Подробная диагностика для этого запуска не сохранена.')].join('\n');}
 async function copyRunError(){if(!errorRun)return;try{await navigator.clipboard.writeText(runErrorText(errorRun));copiedError='Скопировано';}catch{copiedError='Не удалось скопировать. Выделите текст вручную.';}}

 let activeSnapshot=$state<Snapshot|null>(null);
 let busy=$state(false);
 let runtimePolling=false;
 let loaded=$state(false);
 let error=$state('');
 let notice=$state('');
 let editing=$state(false);
 let editingSourceID=$state<string|null>(null);
 let editingJobID=$state<string|null>(null);
 let cronExpr=$state('0 2 * * *');
 let previewTimes=$state<string[]>([]);
 let previewError=$state('');

 let checkingSource=$state(false);
 let sourceForm=$state({name:'',kind:'smb',host:'',share:'',path:'',username:'',domain:'',password:'',database:'',auth_method:'password',private_key:'',key_passphrase:'',clear_password:false,capture_mode:'staging',full_interval_days:7,smb_dialect:'auto'});
 let jobForm=$state({name:'',source_id:'',repository_id:'',retry_count:3,retry_interval_minutes:30});
 let scheduleForm=$state({mode:'daily' as 'daily'|'weekly'|'interval'|'cron',time:'02:00',startDate:'',timezone:'UTC',interval:7,unit:'days',weekdays:[1,2,3,4,5] as number[]});
 const weekdays=[{id:1,label:'Пн'},{id:2,label:'Вт'},{id:3,label:'Ср'},{id:4,label:'Чт'},{id:5,label:'Пт'},{id:6,label:'Сб'},{id:0,label:'Вс'}];
 const canConfigure=$derived(role==='administrator');
 const canRun=$derived(role==='administrator'||role==='backup_operator');
 const canExport=$derived(role==='administrator'||role==='restore_operator');
 const availableStorages=$derived(storages.filter(s=>s.status==='available'||(!!editingJobID&&s.id===jobs.find(j=>j.id===editingJobID)?.repository_id)));
 const activeJobs=$derived(jobs.filter(j=>j.enabled));
 const failedRuns=$derived(runs.filter(r=>r.state==='failed'||r.state==='interrupted'));
 function elapsed(v:string){
  const age=Math.max(0,Math.floor((Date.now()-new Date(v).getTime())/1000));
  if(!Number.isFinite(age))return '';
  return age>=3600?Math.floor(age/3600)+' ч '+Math.floor((age%3600)/60)+' мин':Math.floor(age/60)+' мин '+age%60+' с';
 }
 function activeRun(job:Job){
  return runs.find(r=>r.task_id===job.id&&!r.finished_at);
 }
 const fmt=(v:string)=>{if(!v)return '—';const d=new Date(v);return Number.isNaN(d.getTime())?'—':d.toLocaleString('ru-RU',{dateStyle:'short',timeStyle:'short'});};
 const size=(bytes:number)=>new Intl.NumberFormat('ru-RU',{maximumFractionDigits:1}).format(bytes/1073741824)+' ГиБ';
 function sourceType(kind:string){return ({smb:'SMB',smb1:'SMB',sftp:'SFTP',postgres:'PostgreSQL',postgres_1c:'Postgres Pro для 1С',local:'Локальный каталог'} as Record<string,string>)[kind]??kind;}
 function sourcePath(s:Source){return ['smb','smb1'].includes(s.kind)?'//'+s.host+'/'+s.share+(s.path?'/'+s.path:''):['postgres','postgres_1c'].includes(s.kind)?s.host+'/'+s.database:s.kind==='sftp'?s.host+':'+s.path:s.path;}
 function stateLabel(state:string){return ({completed:'Завершено',completed_with_warnings:'С предупреждениями',failed:'Ошибка',queued:'В очереди',preflight:'Проверка',preparing:'Подготовка',capturing:'Копирование',committing:'Сохранение',verifying:'Проверка данных',publishing:'Публикация манифеста',finalizing:'Запись в каталог',reconciling:'Проверка после сбоя',waiting_for_source:'Ожидание источника',interrupted:'Прервано',cancelled:'Отменено'} as Record<string,string>)[state]??state;}
 function runTone(state:string){
  if(state==='completed')return 'good-state';
  if(['failed','interrupted'].includes(state))return 'error-state';
  if(['queued','waiting_for_source','completed_with_warnings'].includes(state))return 'warn-state';
  if(state==='cancelled')return 'muted';
  return 'active-state';
 }
 function runDuration(run:Run){
  return run.finished_at
   ?formatDuration(Date.parse(run.finished_at)-Date.parse(run.started_at))
   :elapsed(run.started_at)||'—';
 }
 function scheduleText(p:Profile){
  if(!p)return '—';
  const at=String(p.hour).padStart(2,'0')+':'+String(p.minute).padStart(2,'0');
  if(p.mode==='cron')return 'Гибкое расписание · '+p.timezone;
  if(p.mode==='daily')return 'Каждый день в '+at+' · '+p.timezone;
  if(p.mode==='weekly')return p.days_of_week.split(',').map(n=>weekdays.find(x=>x.id===Number(n))?.label??n).join(', ')+' в '+at+' · '+p.timezone;
  const units:Record<string,string>={minutes:'мин.',hours:'ч.',days:'дн.'};
  return 'Каждые '+p.interval_value+' '+(units[p.interval_unit]??p.interval_unit)+' с '+p.first_run.replace('T',' ')+' · '+p.timezone;
 }
 function failureText(code:string){
  const descriptions:Record<string,string>={
   source_permission_denied:'Нет прав на чтение источника (ACL / ограничения systemd)',
   ssh_host_key_changed:'Ключ SSH-сервера изменился: соединение заблокировано. Сверьте отпечаток сервера.',
   source_unavailable:'Источник отсутствует или скрыт ограничениями службы',
   storage_unavailable:'Хранилище недоступно. Проверьте состояние тома и репозитория',
   executor_error:'Ошибка во время копирования (подробности в журнале службы)',
   capture_failed:'Не удалось прочитать или подготовить данные источника',
   restic_interrupted:'Процесс Restic завершился во время попытки',
   restic_backup_failed:'Restic не смог записать резервную копию в хранилище',
   restic_partial_backup:'Restic прочитал не все данные. Снимок не добавлен в историю',
   restic_verification_failed:'Не удалось проверить целостность данных в хранилище',
   repository_busy:'Хранилище занято другой операцией. Задание будет повторено.',
   restic_repository_locked:'Хранилище занято другой операцией Restic или блокировка недоступна для снятия',
   restic_manifest_failed:'Не удалось сохранить или проверить метаданные снимка',
   snapshot_catalog_failed:'Снимок записан, но его не удалось добавить в каталог',
   process_restart:'Копирование прервано остановкой службы',
   retry_exhausted:'Лимит повторов исчерпан',
   retry_cancelled:'Ожидающий повтор отменён',
   network_unavailable:'Соединение с источником прервано',
   source_name_too_long:'Имя или путь слишком длинные',
   staging_write_failed:'Ошибка записи временной копии',
   operation_timeout:'Истекло время ожидания подключения или передачи данных',
   storage_full:'Недостаточно места на целевом диске',
   repository_integrity:'Нарушена целостность репозитория',
   source_authentication_failed:'Источник отклонил учётные данные',
   storage_authentication_failed:'Не удалось открыть репозиторий с сохранёнными ключами',
   mount_protocol:'Сервер отклонил версию SMB или параметры протокола (errno 95)',
   mount_configuration:'Не удалось подготовить монтирование. Проверьте CIFS/SSHFS и настройки',
   mount_path:'Сетевая папка или подкаталог не найдены',
   mount_identity:'Монтирование недоступно или не прошло проверку идентичности',
   mount_failed:'Монтирование не удалось. Проверьте журнал backuphub-remote',
   source_configuration:'Проверьте настройки источника и наличие программ для копирования',
   storage_configuration:'Проверьте настройки хранилища и наличие Restic'
  };
  return descriptions[code]??(code||'—');
 }
 function jobState(j:Job){
  if(j.running||j.reconciling)return stateLabel(j.current_state||'queued');
  if(!j.enabled)return 'Пауза';
  if(j.next_retry){
   if(j.wait_reason==='source_unavailable'||j.wait_reason==='network_unavailable')return 'Ожидание источника';
   if(j.wait_reason==='storage_unavailable'||j.wait_reason==='storage_full')return 'Ожидание хранилища';
   return 'Ожидание повтора';
  }
  return j.manual_queued?'Запуск в очереди':'По расписанию';
 }
 function schedulePayload():Profile{
  const days=scheduleForm.mode==='weekly'?weekdays.filter(x=>scheduleForm.weekdays.includes(x.id)).map(x=>x.id).join(','):'';
  return {mode:scheduleForm.mode,interval_value:scheduleForm.mode==='interval'?scheduleForm.interval:0,
   interval_unit:scheduleForm.mode==='interval'?scheduleForm.unit:'',
   first_run:scheduleForm.startDate+'T'+(scheduleForm.mode==='cron'?'00:00':scheduleForm.time),
   days_of_week:days,timezone:scheduleForm.timezone,cron_expression:scheduleForm.mode==='cron'?cronExpr:'' ,hour:0,minute:0};
 }
 function initializeNew(kind:'sources'|'jobs'){
  editing=true;previewTimes=[];previewError='';
  if(kind==='sources'){
   editingSourceID=null;
   sourceForm={name:'',kind:'smb',host:'',share:'',path:'',username:'',domain:'',password:'',database:'',auth_method:'password',private_key:'',key_passphrase:'',clear_password:false,capture_mode:'staging',full_interval_days:7,smb_dialect:'auto'};
  }else{
   editingJobID=null;jobForm={name:'',source_id:'',repository_id:'',retry_count:3,retry_interval_minutes:30};
   const date=new Date();date.setDate(date.getDate()+1);scheduleForm={mode:'daily',time:'02:00',startDate:[date.getFullYear(),String(date.getMonth()+1).padStart(2,'0'),String(date.getDate()).padStart(2,'0')].join('-'),timezone:Intl.DateTimeFormat().resolvedOptions().timeZone||'UTC',interval:7,unit:'days',weekdays:[1,2,3,4,5]};
   cronExpr='0 2 * * *';
  }
 }
 function initializeSource(s:Source){
  editing=true;editingSourceID=s.id;
  sourceForm={name:s.name,kind:s.kind==='smb1'?'smb':s.kind,host:s.host,share:s.share,path:s.path,username:s.domain&&s.username.startsWith(s.domain+'\\')?s.username.slice(s.domain.length+1):s.username,domain:s.domain||'',password:'',database:s.database,auth_method:s.auth_method||'password',private_key:'',key_passphrase:'',clear_password:false,capture_mode:s.capture_mode||'staging',full_interval_days:s.full_interval_days||7,smb_dialect:s.smb_dialect||'auto'};
 }
 function initializeJob(j:Job){
  editing=true;editingJobID=j.id;previewTimes=[];previewError='';
  jobForm={name:j.name,source_id:j.source_id,repository_id:j.repository_id,retry_count:j.retry_count,retry_interval_minutes:j.retry_interval_minutes};
  scheduleForm.mode=j.schedule.mode;
  scheduleForm.interval=j.schedule.interval_value||7;
  scheduleForm.unit=j.schedule.interval_unit||'days';
  scheduleForm.time=j.schedule.first_run?.slice(11,16)||String(j.schedule.hour).padStart(2,'0')+':'+String(j.schedule.minute).padStart(2,'0');
  scheduleForm.startDate=j.schedule.first_run?.slice(0,10)||scheduleForm.startDate;
  scheduleForm.timezone=j.schedule.timezone||'UTC';
  scheduleForm.weekdays=(j.schedule.days_of_week||'').split(',').filter(x=>x!=='').map(Number);
  cronExpr=j.schedule.cron_expression||'0 2 * * *';
 }
 function startNew(kind:'sources'|'jobs'){navigatePath('/'+kind+'/new');}
 function beginEditSource(s:Source){navigatePath('/sources/'+s.id+'/edit');}
 function beginEditJob(j:Job){navigatePath('/jobs/'+j.id+'/edit');}
 async function previewSchedule(){
  previewError='';previewTimes=[];
  try{
   const result=await api<{next_runs:string[]}>('/jobs/preview',jsonBody(schedulePayload()));
   previewTimes=result.next_runs;
  }catch(e){previewError=e instanceof Error?e.message:'Проверьте расписание';}
 }
 function csrf(){return decodeURIComponent(document.cookie.split('; ').find(c=>c.startsWith('backuphub_csrf='))?.slice('backuphub_csrf='.length)??'');}
 async function api<T>(path:string,opts:RequestInit={}):Promise<T>{const r=await fetch('/api/v1/backup'+path,{credentials:'same-origin',...opts});const body=await r.json().catch(()=>null);
  if(!r.ok)throw new Error(body?.error??'Ошибка запроса: HTTP '+r.status);return body as T;}
 function jsonBody(value:unknown):RequestInit{return {method:'POST',headers:{'Content-Type':'application/json','X-BackupHub-CSRF':csrf()},body:JSON.stringify(value)};}
 function actionBody():RequestInit{return {method:'POST',headers:{'X-BackupHub-CSRF':csrf()}};}
 async function refresh(){
  busy=true;error='';
  try{
   const responses=await Promise.allSettled([
    api<{sources:Source[]}>('/sources'),
    api<{storages:Storage[]}>('/storages'),
    api<{jobs:Job[]}>('/jobs'),
    api<{sources:Summary[]}>('/snapshot-summary'),
    api<{runs:Run[]}>('/runs')
   ]);
   if(responses[0].status==='fulfilled')sources=responses[0].value.sources;
   if(responses[1].status==='fulfilled')storages=responses[1].value.storages;
   if(responses[2].status==='fulfilled')jobs=responses[2].value.jobs;
   if(responses[3].status==='fulfilled'){summaries=responses[3].value.sources;summaryReady=true;}else{summaryReady=false;}
   if(responses[4].status==='fulfilled')runs=responses[4].value.runs;
   const names=['Источники','Хранилища','Задания','История копий','Журнал выполнения'];
   const failures=responses.flatMap((r,i)=>r.status==='rejected'?[names[i]+': '+(r.reason instanceof Error?r.reason.message:'ошибка запроса')]:[]);
   if(failures.length>0)error=failures.join('; ');
   loaded=true;
   if(!route.snapshotId&&(section==='history'||(section==='sources'&&sourceID)))await refreshSnapshots();
   if(section==='sources'&&sourceID)await refreshSourceRuns();
  }catch(e){error=e instanceof Error?e.message:'Данные недоступны';}
  finally{busy=false;}
 }
 async function refreshRuntime(){
  if(runtimePolling)return;runtimePolling=true;
  // Poll only the lightweight SQLite endpoints; never force restic list/
  // storage discovery while a backup is running.
  try{
   const [j,r]=await Promise.all([
    api<{jobs:Job[]}>('/jobs'),
    api<{runs:Run[]}>('/runs')
   ]);
   const hasNewSnapshot=r.runs.some(next=>next.snapshot_id&&!runs.some(previous=>previous.id===next.id&&previous.snapshot_id===next.snapshot_id));
   jobs=j.jobs;runs=r.runs;
   if(hasNewSnapshot||section==='sources'||section==='history'){
    await refreshSummary();
    if(!route.snapshotId&&(section==='history'||(section==='sources'&&sourceID&&sourceTab==='copies')))await refreshSnapshots();
   }
   if(section==='sources'&&sourceID)await refreshSourceRuns();
  }catch{ /* Keep the last known state; manual Refresh gives diagnostics. */ }finally{runtimePolling=false;}
 }
 async function refreshSummary(){
  const result=await api<{sources:Summary[]}>('/snapshot-summary');
  summaries=result.sources;summaryReady=true;
 }
 function summaryFor(id:string){return summaries.find(s=>s.source_id===id);}
 function storageName(id:string){return storages.find(s=>s.id===id)?.name??id;}
 function sourceFreshness(id:string){
  const active=jobs.filter(j=>j.source_id===id&&j.enabled);
  if(!active.length)return 'none';
  const states=active.map(j=>j.copy_status??'unknown');
  for(const value of ['missing','overdue','unknown','pending'])if(states.includes(value))return value;
  return states.every(v=>v==='current')?'current':'unknown';
 }
 function freshnessLabel(status:string){return ({none:'Нет активных заданий',missing:'Нет копии по заданию',overdue:'Просрочена',unknown:'Не определена',pending:'Ожидается копия',current:'По расписанию',paused:'Пауза'} as Record<string,string>)[status]??'Не определена';}
 function freshnessTone(status:string){return status==='current'?'good-state':status==='missing'||status==='overdue'?'error-state':status==='pending'||status==='unknown'?'warn-state':'muted';}
 function nextSourceRun(id:string){
  return jobs.filter(j=>j.source_id===id&&j.enabled&&j.next_run).map(j=>j.next_run).sort()[0]??'';
 }
 async function refreshSourceRuns(){
  const id=sourceID;if(!id)return;
  const request=++sourceRunRequest;
  try{
   const result=await api<{runs:Run[]}>('/runs?source_id='+encodeURIComponent(id));
   if(request===sourceRunRequest&&id===sourceID){sourceRuns=result.runs;sourceRunsReady=true;}
  }catch(e){if(request===sourceRunRequest&&id===sourceID){sourceRunsReady=false;error=e instanceof Error?e.message:'Журнал недоступен';}}
 }
 function resetFilters(){
  page=0;repositoryFilter='';verificationFilter='';dateFrom='';dateTo='';sortOrder='desc';groupSources=false;snapshotError='';activeSnapshot=null;
 }
 function goToSource(id:string){navigatePath('/sources/'+id+'/copies');}
 function changeSourceTab(tab:SourceTab){navigatePath('/sources/'+sourceID+'/'+tab);}
 function accessLabel(status?:string){
  return ({ok:'Доступен',denied:'Нет прав',missing:'Не найден',auth_failed:'Ошибка входа',timeout:'Тайм-аут',network:'Нет связи',host_key:'Ключ SSH изменился',unsupported:'Не поддерживается',invalid:'Неверный путь',error:'Ошибка доступа'} as Record<string,string>)[status??'']??'Не проверялся';
 }
 function accessTone(status?:string){return status==='ok'?'good-state':status?'error-state':'muted';}
 function copyButtonLabel(id:string){return 'Резервные копии ('+(summaryReady?(summaryFor(id)?.count??0):'—')+')';}
 function openSource(id:string){goToSource(id);}
 function resetSource(){sourceID='';sourceRunRequest++;snapshotRequest++;snapshotLoading=false;sourceRuns=[];sourceRunsReady=false;resetFilters();}
 function applyFilters(){page=0;activeSnapshot=null;snapshots=[];snapshotTotal=0;void refreshSnapshots();}
 function movePage(n:number){page=n;activeSnapshot=null;void refreshSnapshots();}
 async function refreshSnapshots(){
  const request=++snapshotRequest;
  const q=new URLSearchParams({limit:String(pageSize),offset:String(page*pageSize),order:sortOrder});
  const id=section==='sources'?sourceID:historySource;
  if(id)q.set('source_id',id);
  if(section==='history'&&groupSources)q.set('group','source');
  if(repositoryFilter)q.set('repository_id',repositoryFilter);
  if(verificationFilter)q.set('verification',verificationFilter);
  if(dateFrom)q.set('from',new Date(dateFrom+'T00:00:00').toISOString());
  if(dateTo){const end=new Date(dateTo+'T00:00:00');end.setDate(end.getDate()+1);q.set('to',end.toISOString());}
  snapshotLoading=true;
  try{
   const result=await api<SnapshotPage>('/snapshots?'+q);
   if(request!==snapshotRequest)return;
   snapshots=result.snapshots;snapshotTotal=result.total;snapshotError='';
   if(page>0&&page*pageSize>=snapshotTotal){page=Math.max(0,Math.ceil(snapshotTotal/pageSize)-1);void refreshSnapshots();return;}
   if(activeSnapshot)activeSnapshot=snapshots.find(snapshot=>snapshot.id===activeSnapshot?.id)??activeSnapshot;
  }catch(e){if(request===snapshotRequest){snapshotError=e instanceof Error?e.message:'Копии недоступны';snapshots=[];snapshotTotal=0;}}
  finally{if(request===snapshotRequest)snapshotLoading=false;}
 }
 function showSnapshot(snapshot:Snapshot){
  navigatePath(sourceID?'/sources/'+sourceID+'/copies/snapshot/'+snapshot.id:'/history/'+snapshot.id);
 }
 function openRunSnapshot(id:string){
  navigatePath(sourceID?'/sources/'+sourceID+'/copies/snapshot/'+id:'/history/'+id);
 }
 async function loadSnapshot(id:string){
  const request=++snapshotRouteRequest;
  try{
   const snapshot=await api<Snapshot>('/snapshots/'+encodeURIComponent(id));
   if(request!==snapshotRouteRequest)return;
   if(route.sourceId&&snapshot.source_id!==route.sourceId)throw new Error('Снимок не относится к выбранному источнику');
   activeSnapshot=snapshot;onPageTitle(snapshot.source_name+' · '+fmt(snapshot.created_at));
  }catch(e){if(request===snapshotRouteRequest)snapshotLoadError=e instanceof Error?e.message:'Снимок недоступен';}
 }
 async function runAction(fn:()=>Promise<void>){busy=true;error='';notice='';
  try{await fn();await refresh();}catch(e){error=e instanceof Error?e.message:'Операция не выполнена';}
  finally{busy=false;}
 }
 type AccessCheck={access_status:string;access_hint:string;access_checked_at:string};
 async function requestSourceCheck(id:string){
  return api<AccessCheck>('/sources/'+encodeURIComponent(id)+'/check',actionBody());
 }
 async function verifySavedSource(s:Source){
  busy=true;checkingSource=true;error='';notice='';
  try{
   const result=await requestSourceCheck(s.id);
   await refresh();
   if(result.access_status==='ok')notice='Источник «'+s.name+'»: подключение проверено.';
   else error='Источник «'+s.name+'»: '+result.access_hint;
  }catch(e){error=e instanceof Error?e.message:'Проверка недоступна';}
  finally{busy=false;checkingSource=false;}
 }
 async function saveSource(){
  saving=true;busy=true;error='';notice='';
  let saved:Source|undefined;
  const editingID=editingSourceID;
  try{
   const payload={...sourceForm};
   if(payload.kind==='local'){
    payload.host='';payload.username='';payload.password='';payload.private_key='';payload.key_passphrase='';payload.clear_password=false;payload.auth_method='';
   }else if(payload.kind==='sftp'&&payload.auth_method==='key'){
    payload.password='';payload.clear_password=false;
   }else{
    payload.private_key='';payload.key_passphrase='';if(payload.kind!=='sftp')payload.auth_method='';
    if(payload.clear_password)payload.password='';
   }
   if(!['smb','sftp'].includes(payload.kind)){payload.capture_mode='';payload.full_interval_days=0;}
   if(payload.capture_mode!=='mount_incremental')payload.full_interval_days=0;
   if(payload.kind!=='smb'){payload.smb_dialect='';payload.domain='';}
   const opts=jsonBody(payload);
   saved=await api<Source>(editingID?'/sources/'+encodeURIComponent(editingID):'/sources',editingID?{...opts,method:'PUT'}:opts);
   // Save remains possible for offline sources. On failure keep the editor
   // open using the newly saved ID, so a retry cannot create a duplicate.
   checkingSource=true;
   const check=await requestSourceCheck(saved.id);
   await refresh();
   if(section!=='sources')return;
   if(check.access_status==='ok'){
    editorBaseline='';saving=false;
    notice='Источник «'+saved.name+'» сохранён, доступ проверен.';
    backTo('/sources',true);
   }else{
    retainSavedSource(saved,'Источник сохранён, но проверка не прошла: '+check.access_hint);
   }
  }catch(e){
   if(saved&&section==='sources'){
    await refresh();retainSavedSource(saved,'Источник сохранён, но проверить доступ не удалось: '+(e instanceof Error?e.message:'Ошибка запроса'));
   }else error=e instanceof Error?e.message:'Источник не сохранён';
  }finally{busy=false;checkingSource=false;saving=false;}
 }
 function retainSavedSource(saved:Source,message:string){
  initializeSource(saved);editorBaseline=editorValue();
  const path='/sources/'+saved.id+'/edit';
  routeKey=path; // Already initialized from saved values; preserve the diagnostic.
  navigatePath(path,{replace:true,force:true});onPageTitle('Редактирование · '+saved.name);
  error=message;
 }
 async function saveJob(){
  saving=true;busy=true;error='';notice='';
  try{
   const opts=jsonBody({...jobForm,schedule:schedulePayload()});
   const result=await api<Job>(editingJobID?'/jobs/'+encodeURIComponent(editingJobID):'/jobs',
    editingJobID?{...opts,method:'PUT'}:opts);
   await refresh();
   editorBaseline='';saving=false;notice='Задание «'+result.name+'» сохранено';
   backTo('/jobs',true);
  }catch(e){error=e instanceof Error?e.message:'Задание не сохранено';}
  finally{busy=false;saving=false;}
 }
 async function changeRetry(job:Job,cancel:boolean){
  await runAction(async()=>{
   await api('/jobs/'+encodeURIComponent(job.id)+(cancel?'/cancel-retry':'/retry'),jsonBody({operation_id:job.operation_id}));
   notice=cancel?'Ожидающий повтор отменён':'Повтор готов к запуску';
  });
 }
 async function jobAction(id:string,op:'run'|'pause'|'resume'){await runAction(async()=>{await api('/jobs/'+encodeURIComponent(id)+'/'+op,actionBody());notice=op==='run'?'Запуск в очереди. Результат появится в журнале выполнения.':op==='pause'?'Задание приостановлено':'Задание включено';});}
 async function togglePin(s:Snapshot){
  if(s.pinned&&!window.confirm('Снять закрепление снимка? Он снова сможет быть удалён политикой хранения.'))return;
  await runAction(async()=>{
   await api('/snapshots/'+encodeURIComponent(s.id)+'/pin',{...jsonBody({pinned:!s.pinned}),method:'PUT'});
   notice=s.pinned?'Закрепление снимка снято.':'Снимок закреплён: политика хранения не удалит его.';
  });
 }
 function weekdayToggle(day:number,checked:boolean){scheduleForm.weekdays=checked?[...scheduleForm.weekdays,day]:scheduleForm.weekdays.filter(n=>n!==day);}
 onMount(()=>{
  const unregister=registerGuard(canLeave,dirty);
  void refresh();
  const poll=setInterval(()=>{if(!busy&&!saving)void refreshRuntime();},5000);
  return ()=>{rememberFilters();snapshotRouteRequest++;clearInterval(poll);unregister();};
 });
 $effect(()=>{
  const scheduleKey=[scheduleForm.mode,scheduleForm.time,scheduleForm.startDate,scheduleForm.timezone,scheduleForm.interval,scheduleForm.unit,scheduleForm.weekdays.join(','),cronExpr].join('|');
  void scheduleKey;
  previewTimes=[];previewError='';
 });
 $effect(()=>{
  const current=route;
  if(!loaded)return;
  untrack(()=>{
   if(routeKey===current.path)return;
   if(errorDialog?.open)errorDialog.close();
   rememberFilters();routeKey=current.path;
   editing=false;editorBaseline='';editorUnavailable=false;error='';snapshotLoadError='';snapshotRouteRequest++;
   // Clear secret fields as soon as the editor is left.
   sourceForm.password='';sourceForm.private_key='';sourceForm.key_passphrase='';
   resetSource();historySource='';snapshots=[];snapshotTotal=0;
   restoreFilters(current.path);
   if(current.editor&&['sources','jobs'].includes(current.section)){
    if(current.editor==='new'){initializeNew(current.section as 'sources'|'jobs');onPageTitle('Создание');}
    else if(current.section==='sources'){
     const item=sources.find(s=>s.id===current.id);
     if(item&&item.kind!=='recovered'){initializeSource(item);onPageTitle('Редактирование · '+item.name);}
     else editorUnavailable=true;
    }else{
     const item=jobs.find(j=>j.id===current.id);
     if(item){initializeJob(item);onPageTitle('Редактирование · '+item.name);}
     else editorUnavailable=true;
    }
    editorBaseline=editing?editorValue():'';
    if(editing)void tick().then(()=>document.querySelector<HTMLElement>('.editor-card input')?.focus({preventScroll:true}));
   }else if(current.retention){
    const item=jobs.find(j=>j.id===current.id);
    onPageTitle(item?'Политика хранения · '+item.name:'Политика хранения');
   }else if(current.snapshotId){
    sourceID=current.sourceId??'';void loadSnapshot(current.snapshotId);
   }else if(current.sourceId){
    sourceID=current.sourceId;sourceTab=current.sourceTab??'copies';
    const item=sources.find(s=>s.id===sourceID);
    onPageTitle((item?.name??'Источник')+' · '+({copies:'Копии',jobs:'Задания',runs:'Журнал',properties:'Свойства'}[sourceTab]));
    if(sourceTab==='copies')void refreshSnapshots();
    void refreshSourceRuns();
   }else if(current.section==='history')void refreshSnapshots();
  });
 });
</script>

<section class="work-area">
 {#if section!=='storages'||!loaded}<header class="workspace-header">
  <div>
   <h1>{route.retention?'Политика хранения':route.snapshotId?'Содержимое резервной копии':route.storageCheck?'Проверки хранилища':route.editor&&section==='storages'?'Новое хранилище':route.editor&&section!=='storages'?(route.editor==='new'?(section==='jobs'?'Новое задание':'Новый источник'):(section==='jobs'?'Редактирование задания':'Редактирование источника')):({overview:'Обзор',jobs:'Задания',sources:'Источники',storages:'Хранилища',history:'История копий',runs:'Журнал выполнения'} as Record<Section,string>)[section]} {#if loaded&&!route.editor&&!route.sourceId&&!route.snapshotId&&!route.storageCheck&&!route.retention}{#if section==='sources'}<span class="count">{visibleSources.length} / {sources.length}</span>{:else if section==='jobs'}<span class="count">{visibleJobs.length} / {jobs.length}</span>{:else if section==='runs'}<span class="count">{runs.length}</span>{/if}{/if}</h1>

  </div>
  <div class="heading-actions">
   {#if route.editor||route.snapshotId||route.sourceId||route.storageCheck||route.retention}<button class="outline" disabled={saving} onclick={()=>backTo()}>← Назад</button>{/if}
   {#if !route.editor&&!route.snapshotId}<button class="outline" onclick={()=>void refresh()} disabled={busy}>Обновить</button>{/if}
   {#if canConfigure&&!route.editor&&!route.sourceId&&!route.snapshotId&&!route.retention&&!route.storageCheck&&['sources','jobs'].includes(section)}<button class="primary" disabled={busy} onclick={()=>startNew(section as 'sources'|'jobs')}>＋ {section==='sources'?'Источник':'Задание'}</button>{/if}
  </div>
 </header>{/if}
 {#if error}<div class="error" role="alert">{error}</div>{/if}
 {#if notice}<div class="notice" role="status">{notice}</div>{/if}
 {#if !loaded}
  <section class="detail-card">Загрузка данных…</section>
 {:else if route.snapshotId}
  {#if snapshotLoadError}<section class="detail-card"><p class="error" role="alert">{snapshotLoadError}</p><button class="outline" onclick={()=>void loadSnapshot(route.snapshotId!)}>Повторить</button></section>
  {:else if activeSnapshot}<section class="detail-card">{#key activeSnapshot.id}<SnapshotBrowser snapshot={activeSnapshot} {canExport} onClose={()=>backTo()}/>{/key}</section>
  {:else}<section class="detail-card">Загрузка снимка…</section>{/if}
 {:else if editorUnavailable||route.sourceId&&!selectedSource}
  <section class="detail-card"><p class="error" role="alert">Объект не найден или недоступен.</p><button class="outline" onclick={()=>backTo()}>Вернуться</button></section>
 {:else if section==='overview'}
  <div class="metrics">
   <div class="metric"><span>Активные задания</span><strong>{activeJobs.length}</strong><small>Всего заданий: {jobs.length}</small></div>
   <div class="metric"><span>Источники</span><strong>{sources.length}</strong><small>Зарегистрировано в системе</small></div>
   <div class="metric"><span>Снимки</span><strong>{summaryReady?totalCopies:"—"}</strong><small>В каталоге копий</small></div>
   <div class="metric"><span>Ошибки в журнале</span><strong class:danger-text={failedRuns.length>0}>{failedRuns.length}</strong><small>Среди последних {runs.length} запусков</small></div>
  </div>
  <div class="two-column">
   <section class="detail-card">
    <div class="section-head"><h2>Задания</h2><button class="text-button" onclick={()=>onNavigate('jobs')}>Все задания →</button></div>
    {#if jobs.length===0}<div class="empty-state"><strong>Пока нет заданий</strong><p>Добавьте источник, затем создайте задание с хранилищем и периодичностью.</p><button class="outline" onclick={()=>onNavigate('jobs')}>Перейти к заданиям</button></div>
    {:else}<div class="compact-list">{#each jobs.slice(0,6) as j(j.id)}<div class="compact-row"><div><strong>{j.name}</strong><small>{j.source_name} · {storages.find(s=>s.id===j.repository_id)?.name??j.repository_id}</small></div><span class:muted={!j.enabled} class:good-state={j.enabled} class="status">{j.enabled?'Активно':'Пауза'}</span></div>{/each}</div>{/if}
   </section>
   <section class="detail-card">
    <div class="section-head"><h2>Последние запуски</h2><button class="text-button" onclick={()=>onNavigate('runs')}>Весь журнал →</button></div>
    {#if runs.length===0}<div class="empty-state"><strong>Запусков ещё не было</strong><p>Здесь появится история выполнения заданий.</p></div>
    {:else}<div class="compact-list">{#each runs.slice(0,6) as r(r.id)}<div class="compact-row"><div><strong>{jobs.find(j=>j.id===r.task_id)?.name??r.task_id.slice(0,8)}</strong><small>{fmt(r.started_at)}</small></div><span class={'status '+runTone(r.state)}>{stateLabel(r.state)}</span></div>{/each}</div>{/if}
   </section>
  </div>
 {:else if section==='sources'}
  {#if route.editor&&editing&&canConfigure}
   <section class="detail-card editor-card">

    <form class="form-grid" onsubmit={(e)=>{e.preventDefault();void saveSource();}}>
     <fieldset class="source-fields" disabled={busy}>
     <label>Название источника<input bind:value={sourceForm.name} maxlength="120" required placeholder="Документы"/></label>
     <label>Тип источника<select bind:value={sourceForm.kind}><option value="smb">Сетевая папка SMB</option><option value="sftp">Сервер Linux · SSH/SFTP</option><option value="local">Локальный каталог</option><option value="postgres">PostgreSQL</option><option value="postgres_1c">Postgres Pro для 1С</option></select></label>
     {#if sourceForm.kind!=='local'}
      <label>Адрес сервера<input bind:value={sourceForm.host} required placeholder="server.example.com"/></label>
      {#if sourceForm.kind==='smb'}<label>Домен (необязательно)<input bind:value={sourceForm.domain} autocomplete="off" placeholder="OFFICE"/></label>{/if}
      <label>Пользователь<input bind:value={sourceForm.username} autocomplete="off" required/></label>
      {#if sourceForm.kind==='sftp'}
       <label class="full">Способ входа
        <select bind:value={sourceForm.auth_method}>
         <option value="password">Логин и пароль</option>
         <option value="key">Логин и приватный SSH-ключ</option>
        </select>
       </label>
       {#if sourceForm.auth_method==='key'}
        <label class="full">Приватный ключ
         <textarea rows="7" bind:value={sourceForm.private_key} required={!editingSourceID} placeholder="-----BEGIN OPENSSH PRIVATE KEY-----"></textarea>
         <small class="helper">Поддерживаются OpenSSH и PuTTY PPK (версии 2 и 3). Ключ хранится в зашифрованном хранилище BackupHub.</small>
        </label>
        <label class="full">Загрузить файл приватного ключа
         <input type="file" accept=".key,.pem,.ppk,.txt" onchange={async(e)=>{const file=e.currentTarget.files?.[0];if(file){if(file.size>65536){error='Файл ключа превышает 64 КиБ';return;}sourceForm.private_key=await file.text();}}}/>
        </label>
        <label class="full">Парольная фраза к приватному ключу
         <input type="password" bind:value={sourceForm.key_passphrase} autocomplete="new-password" placeholder="Не требуется для незашифрованного ключа"/>
         {#if editingSourceID}<small class="helper">Для замены парольной фразы загрузите ключ повторно.</small>{/if}
        </label>
       {:else}
        <label class="full">Пароль SSH
         <input type="password" bind:value={sourceForm.password} autocomplete="new-password" disabled={sourceForm.clear_password}/>
         {#if editingSourceID}<small class="helper">Пустое поле сохраняет прежний пароль. Чтобы удалить его, выберите «Без пароля».</small>{:else}<small class="helper">Оставьте пустым, если сервер допускает вход без пароля.</small>{/if}
        </label>
       {/if}
       <p class="helper full">При первом подключении BackupHub автоматически запомнит публичный ключ сервера (TOFU). При изменении ключа соединение будет заблокировано. Сохранённый отпечаток SHA-256 отображается в списке источников.</p>
      {:else}
       <label>Пароль<input type="password" bind:value={sourceForm.password} autocomplete="new-password" disabled={sourceForm.clear_password}/>
        {#if editingSourceID}<small class="helper">Пустое поле сохраняет прежний пароль. Чтобы удалить его, выберите «Без пароля».</small>{:else}<small class="helper">Оставьте пустым, если сервер допускает вход без пароля.</small>{/if}
       </label>
      {/if}
     {/if}
     {#if editingSourceID&&sourceForm.kind!=='local'&&!(sourceForm.kind==='sftp'&&sourceForm.auth_method==='key')}
      <label class="full clear-password"><input type="checkbox" bind:checked={sourceForm.clear_password}/> Без пароля (удалить сохранённый пароль)</label>
     {/if}
     {#if sourceForm.kind==='smb'}
      <label>Общая папка<input bind:value={sourceForm.share} required placeholder="Shared"/></label>
      <label>Подкаталог<input bind:value={sourceForm.path} placeholder="Documents"/></label>
      <p class="helper full">Версия определяется автоматически. Если сервер поддерживает SMB2 или SMB3, BackupHub использует современный протокол. Для сервера только с SMB1 нужны NTLMv2 и подписывание. Гостевой SMB без подписывания не поддерживается.</p>
     {:else if ['postgres','postgres_1c'].includes(sourceForm.kind)}
      <label>База данных<input bind:value={sourceForm.database} required/></label>
      {#if sourceForm.kind==='postgres_1c'}<p class="helper full">Данные public.config сохраняются отдельным двоичным потоком. Восстановление выполняется в совместимую отдельную базу.</p>{/if}
     {:else}
      <label class="full">Путь к каталогу<input bind:value={sourceForm.path} required placeholder="/home/user/.config"/></label>
     {/if}
     {#if ['smb','sftp'].includes(sourceForm.kind)}
      <label class="full">Метод резервного копирования
       <select bind:value={sourceForm.capture_mode}>
        <option value="staging">Классический · временная копия</option>
        <option value="mount_full">Прямой · полное чтение</option>
        <option value="mount_incremental">Прямой · инкрементальный по метаданным</option>
       </select>
      </label>
      {#if sourceForm.capture_mode!=='staging'}
       {#if sourceForm.kind==='smb'}
        <label>Версия SMB (монтирование)
         <select bind:value={sourceForm.smb_dialect}>
          <option value="auto">Автоматически (запоминать успешную)</option>
          <option value="3.1.1">SMB 3.1.1</option>
          <option value="3.02">SMB 3.0.2</option>
          <option value="3.0">SMB 3.0</option>
          <option value="2.1">SMB 2.1</option>
          <option value="2.0">SMB 2.0</option>
         </select>
        </label>
        <p class="helper full">Авто: последняя успешная версия, затем согласование SMB 2.1/3 и при отказе протокола SMB 2.0. SMB1 доступен только в классическом режиме.</p>
       {/if}
       <p class="helper full">BackupHub автоматически монтирует прежний адрес и путь только для чтения. Не нужна локальная копия источника. Для прямого режима нужен пароль или SSH-ключ; для входа без пароля используйте классический режим. На сервере BackupHub нужны {sourceForm.kind==='smb'?'cifs-utils (SMB2/3, без SMB1)':'sshfs и FUSE'} и служба монтирования.</p>
       {#if sourceForm.capture_mode==='mount_incremental'}
        <label>Полное перечитывание (дней)<input type="number" min="1" max="365" required bind:value={sourceForm.full_interval_days}/></label>
        <p class="helper full">Важно: изменение содержимого с прежними размером и временем модификации может остаться незамеченным. Периодическое полное чтение обнаруживает текущую версию, но не восстанавливает пропущенные промежуточные изменения. Проверка целостности Restic не подтверждает свежесть источника.</p>
       {:else}
        <p class="helper full">При каждом запуске читаются все файлы. Сетевой трафик не сокращается, но staging не требуется.</p>
       {/if}
      {/if}
     {/if}
     {#if sourceForm.kind==='local'}
      <p class="helper full">BackupHub работает от пользователя <strong>backuphub</strong> и должен иметь права на чтение источника. Для домашних каталогов может потребоваться настройка ACL.</p>
     {/if}

     <p class="helper full">После сохранения BackupHub проверит подключение и базовый доступ. Если источник недоступен, настройки сохранятся, а здесь можно будет исправить их и повторить проверку.</p>
     <div class="form-actions"><button class="primary" type="submit" disabled={busy}>{checkingSource?'Проверка подключения…':editingSourceID?'Сохранить и проверить':'Добавить и проверить'}</button><button class="outline" type="button" disabled={saving} onclick={cancelEditor}>Отмена</button></div>
     </fieldset>
    </form>
   </section>
  {:else if selectedSource}
   <section class="detail-card">
    <div class="section-head"><h2>{selectedSource.name}</h2><button class="outline" onclick={()=>navigatePath('/sources')}>Все источники</button></div>
    <p class="secondary">{sourceType(selectedSource.kind)} · {sourcePath(selectedSource)}</p>
    <div class="metrics source-metrics">
     <div class="metric"><span>Копий в каталоге</span><strong>{summaryReady?(summaryFor(sourceID)?.count??0):'—'}</strong></div>
     <div class="metric"><span>Последняя копия</span><strong>{fmt(summaryFor(sourceID)?.latest.created_at??'')}</strong><small><span class={'status '+freshnessTone(sourceFreshness(sourceID))}>{freshnessLabel(sourceFreshness(sourceID))}</span></small></div>
     <div class="metric"><span>Следующее копирование</span><strong>{fmt(nextSourceRun(sourceID))}</strong><small>{sourceJobs.filter(j=>j.enabled).length} активных заданий</small></div>
     <div class="metric"><span>Последний запуск</span><strong>{sourceRunsReady?(sourceRuns[0]?stateLabel(sourceRuns[0].state):'Нет запусков'):'—'}</strong><small>{fmt(sourceRuns[0]?.started_at??'')}</small></div>
    </div>
    <div class="heading-actions source-tabs">
     <button class={sourceTab==='copies'?'primary':'outline'} onclick={()=>changeSourceTab('copies')}>Копии</button>
     <button class={sourceTab==='jobs'?'primary':'outline'} onclick={()=>changeSourceTab('jobs')}>Задания</button>
     <button class={sourceTab==='runs'?'primary':'outline'} onclick={()=>changeSourceTab('runs')}>Журнал</button>
     <button class={sourceTab==='properties'?'primary':'outline'} onclick={()=>changeSourceTab('properties')}>Свойства</button>
    </div>
   </section>
   {#if sourceTab==='copies'}{@render snapshotList(false)}
   {:else if sourceTab==='jobs'}
    <section class="detail-card"><div class="section-head"><h2>Задания источника</h2></div>
     {#if !sourceJobs.length}<p>Нет заданий.</p>{:else}
     <div class="table-scroll"><table><thead><tr><th>Название</th><th>Хранилище</th><th>Расписание</th><th>Следующий запуск</th><th>Состояние</th><th>Актуальность копии</th></tr></thead><tbody>
      {#each sourceJobs as j(j.id)}<tr><td>{#if canConfigure}<button class="text-button" disabled={busy||j.running||!!j.operation_id} onclick={()=>beginEditJob(j)}>{j.name}</button>{:else}{j.name}{/if}</td><td>{storageName(j.repository_id)}</td><td>{scheduleText(j.schedule)}</td><td>{j.enabled?fmt(j.next_run):'—'}</td><td>{jobState(j)}</td><td><span class={'status '+freshnessTone(j.copy_status??'unknown')}>{freshnessLabel(j.copy_status??'unknown')}</span><small class="subline">Копия: {fmt(j.last_copy??'')}</small>{#if j.copy_due}<small class="subline">Ожидалась к: {fmt(j.copy_due)}</small>{/if}</td></tr>{/each}
     </tbody></table></div>{/if}
    </section>
   {:else if sourceTab==='runs'}
    <section class="detail-card"><div class="section-head"><h2>Последние запуски источника (до 100)</h2></div>
     {#if !sourceRunsReady}<p>Журнал пока недоступен.</p>{:else if !sourceRuns.length}<p>Нет запусков.</p>{:else}
      <div class="table-scroll"><table><thead><tr><th>Начало</th><th>Задание</th><th>Результат</th><th>Длительность</th><th>Подробности</th></tr></thead><tbody>
       {#each sourceRuns as r(r.id)}<tr><td>{fmt(r.started_at)}</td><td>{jobs.find(j=>j.id===r.task_id)?.name??r.task_id}</td><td><span class={'status '+runTone(r.state)}>{stateLabel(r.state)}</span></td><td>{runDuration(r)}</td><td>{#if r.failure_code}{@render runFailure(r)}{/if}{#if r.snapshot_id}<button class="text-button" onclick={()=>openRunSnapshot(r.snapshot_id!)}>Открыть снимок</button>{/if}</td></tr>{/each}
      </tbody></table></div>{/if}
    </section>
   {:else}
    <section class="detail-card"><h2>Свойства источника</h2><p>{sourceType(selectedSource.kind)} · {sourcePath(selectedSource)}</p><p>Пользователь: {selectedSource.username||'—'}</p>{#if selectedSource.kind==='sftp'}<p>Ключ сервера: {selectedSource.host_key_fingerprint||'Запомнится при первом подключении'}</p>{/if}{#if ['smb','sftp'].includes(selectedSource.kind)}<p>Метод: {selectedSource.capture_mode==='mount_full'?'Прямой · полное чтение':selectedSource.capture_mode==='mount_incremental'?'Прямой · инкрементальный по метаданным':'Классический · временная копия'}</p>{#if selectedSource.capture_mode==='mount_incremental'}<p>Полное перечитывание: каждые {selectedSource.full_interval_days||7} дней</p>{/if}{#if selectedSource.kind==='smb'&&selectedSource.last_smb_dialect}<p>Последняя версия SMB: {selectedSource.last_smb_dialect}</p>{/if}{/if}<p>Доступ: <span class={'status '+accessTone(selectedSource.access_status)}>{accessLabel(selectedSource.access_status)}</span></p>
     {#if selectedSource.access_checked_at}<p class="secondary">Последняя проверка: {fmt(selectedSource.access_checked_at)}</p>{/if}
     {#if selectedSource.access_hint}<p class="secondary">{selectedSource.access_hint}</p>{/if}
     {#if canConfigure&&selectedSource.kind!=='recovered'}<div class="heading-actions"><button class="outline" disabled={busy} onclick={()=>void verifySavedSource(selectedSource!)}>{checkingSource?'Проверка…':'Проверить подключение'}</button><button class="outline" disabled={busy} onclick={()=>beginEditSource(selectedSource!)}>Изменить</button></div>{/if}
    </section>
   {/if}
  {:else}
  <section class="detail-card">

   <div class="list-filters"><label>Поиск<input type="search" bind:value={sourceSearch} placeholder="Имя или путь источника"/></label><label>Тип<select bind:value={sourceKindFilter}><option value="">Все типы</option><option value="smb">SMB</option><option value="sftp">SFTP</option><option value="local">Локальный каталог</option><option value="postgres">PostgreSQL</option><option value="postgres_1c">PostgreSQL для 1С</option><option value="recovered">Восстановленные</option></select></label><label>Доступ<select bind:value={sourceAccessFilter}><option value="">Все состояния</option><option value="ok">Доступен</option><option value="error">Ошибка</option><option value="unknown">Не проверялся</option></select></label>{@render sortControl()}<button class="outline" onclick={()=>{sourceSearch='';sourceKindFilter='';sourceAccessFilter='';listOrder='asc';}}>Сбросить</button></div>
   {#if sources.length===0}<div class="empty-state"><strong>Источников пока нет</strong><p>Добавьте каталог, файловый сервер или базу данных.</p></div>
   {:else if !visibleSources.length}<p class="secondary">Нет источников по выбранным условиям.</p>
   {:else}<div class="table-scroll"><table class="compact-table source-table"><thead><tr><th>Источник</th><th>Доступ</th><th>Копии</th><th>Целостность</th><th>Актуальность</th><th>Запуск</th><th>Действия</th></tr></thead><tbody>
    {#each visibleSources as s(s.id)}{@const summary=summaryFor(s.id)}{@const fresh=sourceFreshness(s.id)}
    <tr><td class="wrap-cell"><button class="text-button" onclick={()=>openSource(s.id)}>{s.name}</button><small class="subline">{sourceType(s.kind)} · {sourcePath(s)}</small>
      {#if ['smb','sftp'].includes(s.kind)}<small class="subline">{s.capture_mode==='mount_full'?'Прямой · полное чтение':s.capture_mode==='mount_incremental'?'Прямой · инкрементальный':'Классический'}</small>{/if}
     </td>
     <td><StatusHint icon={s.access_status==='ok'?'check':s.access_status?'warning':'unknown'} tone={accessTone(s.access_status)} label={'Доступ: '+accessLabel(s.access_status)+(s.access_checked_at?' · '+fmt(s.access_checked_at):'')+(s.access_hint?' · '+s.access_hint:'')}/></td>
     <td><button class="outline copy-icon" title={copyButtonLabel(s.id)+' · Последняя: '+fmt(summary?.latest?.created_at??'')+' · Заданий: '+jobs.filter(j=>j.source_id===s.id).length} aria-label={copyButtonLabel(s.id)} onclick={()=>openSource(s.id)}><NavIcon name="archive" size={18}/>{summaryReady?(summary?.count??0):'—'}</button></td>
     <td><StatusHint icon={!summaryReady?'unknown':summary?.latest?.verification==='data_sha256_verified'?'check':'warning'} tone={!summaryReady?'muted':summary?.latest?.verification==='data_sha256_verified'?'good-state':'warn-state'} label={'Целостность при записи: '+(!summaryReady?'Не определена':!summary?'Нет копий':summary.latest?.verification==='data_sha256_verified'?'Проверено':'Требует проверки')}/></td>
     <td><StatusHint icon={fresh==='current'?'check':fresh==='pending'?'clock':fresh==='missing'||fresh==='overdue'?'warning':'unknown'} tone={freshnessTone(fresh)} label={'Актуальность: '+freshnessLabel(fresh)}/></td>
     <td><StatusHint icon="clock" tone="muted" label={'Следующий запуск: '+fmt(nextSourceRun(s.id))}/></td>
     <td class="action-cell">{#if canConfigure&&s.kind!=='recovered'}<ActionMenu label={'Другие действия · '+s.name}><button class="text-button" disabled={busy} onclick={()=>void verifySavedSource(s)}><NavIcon name="check" size={16}/>Проверить</button><button class="text-button" disabled={busy} onclick={()=>beginEditSource(s)}><NavIcon name="edit" size={16}/>Изменить</button></ActionMenu>{/if}</td>
    </tr>{/each}
   </tbody></table></div>{/if}
  </section>
  {/if}
 {:else if section==='jobs'}
  {#if route.retention}
   {#if jobs.some(j=>j.id===route.id)}
    {#key route.id}<RetentionPane jobId={route.id!} jobName={jobs.find(j=>j.id===route.id)?.name??route.id!}/>{/key}
   {:else}<section class="detail-card"><p class="secondary">Задание не найдено или недоступно.</p></section>{/if}
  {:else if route.editor&&editing&&canConfigure}
   <section class="detail-card editor-card">

    {#if sources.length===0||availableStorages.length===0}
     <div class="empty-state"><strong>Нужны источник и доступное хранилище</strong>
      <p>Добавьте источник и укажите, куда сохранять резервные копии.</p>
      <div class="quick-links"><button class="outline" onclick={()=>onNavigate('sources')}>Источники</button><button class="outline" onclick={()=>onNavigate('storages')}>Хранилища</button></div></div>
    {:else}
     <form class="form-grid" onsubmit={(e)=>{e.preventDefault();void saveJob();}}>
      <fieldset class="source-fields" disabled={saving}>
      <label class="full">Название задания<input bind:value={jobForm.name} required maxlength="120" placeholder="Бэкап рабочих файлов"/></label>
      <label>Источник<select bind:value={jobForm.source_id} required><option value="" disabled>Выберите источник</option>{#each sources as s(s.id)}<option value={s.id}>{s.name} · {sourceType(s.kind)}</option>{/each}</select></label>
      <label>Хранилище<select bind:value={jobForm.repository_id} required><option value="" disabled>Выберите хранилище</option>{#each availableStorages as s(s.id)}<option value={s.id}>{s.name}{s.status!=='available'?' (недоступно)':''}</option>{/each}</select></label>
      <label>Количество повторных попыток<input type="number" min="0" max="10" step="1" required bind:value={jobForm.retry_count}/></label>
      <label>Шаг увеличения интервала, мин<input type="number" min="1" max="525600" step="1" required bind:value={jobForm.retry_interval_minutes}/></label>
      <div class="full schedule-heading"><h3>Расписание</h3><p class="secondary">Все настройки выполняются в этом задании.</p></div>
      <label class="full">Режим планирования
       <select bind:value={scheduleForm.mode} onchange={()=>{previewTimes=[];previewError='';}}>
        <option value="daily">Каждый день</option>
        <option value="weekly">По дням недели</option>
        <option value="interval">Через заданный интервал</option>
        <option value="cron">Гибкий конструктор (как cron)</option>
       </select>
      </label>
      {#if scheduleForm.mode==='interval'}
       <label>Период<input type="number" min={scheduleForm.unit==='minutes'?5:1} max={scheduleForm.unit==='days'?365:scheduleForm.unit==='hours'?8760:525600} step="1" bind:value={scheduleForm.interval} required/></label>
       <label>Единицы<select bind:value={scheduleForm.unit}><option value="minutes">Минуты</option><option value="hours">Часы</option><option value="days">Дни</option></select></label>
      {:else if scheduleForm.mode==='weekly'}
       <div class="full"><span class="field-label">Дни недели</span><div class="weekday-picker">{#each weekdays as d(d.id)}<label><input type="checkbox" checked={scheduleForm.weekdays.includes(d.id)} onchange={(e)=>weekdayToggle(d.id,e.currentTarget.checked)}/>{d.label}</label>{/each}</div></div>
      {:else if scheduleForm.mode==='cron'}
       <CronRuleEditor value={cronExpr} onChange={(v)=>{cronExpr=v;previewTimes=[];previewError='';}}/>
      {/if}
      <label>{scheduleForm.mode==='cron'?'Начать использовать правило с':'Дата первого запуска'}<input type="date" bind:value={scheduleForm.startDate} required/></label>
      {#if scheduleForm.mode!=='cron'}
       <label>Время запуска<input type="time" bind:value={scheduleForm.time} required/></label>
      {/if}
      <label class="full">Часовой пояс<input bind:value={scheduleForm.timezone} required placeholder="Europe/Moscow"/></label>
      <p class="helper full">В режиме интервала отсчёт идёт от выбранной даты. Ручной запуск из списка заданий не изменяет график. В гибком режиме работают правила минут, часов, дней, месяцев и дней недели.</p>
      <div class="preview-block full">
       <button type="button" class="outline" onclick={()=>void previewSchedule()} disabled={busy||(scheduleForm.mode==='weekly'&&scheduleForm.weekdays.length===0)}>Показать ближайшие 5 запусков</button>
       {#if previewError}<p class="error">{previewError}</p>{/if}
       {#if previewTimes.length>0}<div class="preview-list">{#each previewTimes as next}<span>{fmt(next)}</span>{/each}</div>{/if}
      </div>
      <div class="form-actions">
       <button type="submit" class="primary" disabled={busy||(scheduleForm.mode==='weekly'&&scheduleForm.weekdays.length===0)}>{editingJobID?'Сохранить изменения':'Создать задание'}</button>
       <button type="button" class="outline" disabled={saving} onclick={cancelEditor}>Отмена</button>
      </div>
      </fieldset>
     </form>
    {/if}
   </section>
  {:else}
  <section class="detail-card">

   <div class="list-filters"><label>Поиск<input type="search" bind:value={jobSearch} placeholder="Имя задания или источника"/></label><label>Состояние<select bind:value={jobStatus}><option value="">Все состояния</option><option value="scheduled">По расписанию</option><option value="running">Выполняется</option><option value="retry">Ожидает повтора</option><option value="queued">В очереди / операция</option><option value="paused">Пауза</option></select></label><label>Источник<select bind:value={jobSourceFilter}><option value="">Все источники</option>{#each sources as s(s.id)}<option value={s.id}>{s.name}</option>{/each}</select></label><label>Хранилище<select bind:value={jobStorageFilter}><option value="">Все хранилища</option>{#each storages as st(st.id)}<option value={st.id}>{st.name}</option>{/each}</select></label>{@render sortControl()}<button class="outline" onclick={()=>{jobSearch='';jobStatus='';jobSourceFilter='';jobStorageFilter='';listOrder='asc';}}>Сбросить</button></div>
   {#if jobs.length===0}<div class="empty-state"><strong>Заданий пока нет</strong><p>Создайте задание, выберите источник, хранилище и расписание.</p></div>
   {:else if !visibleJobs.length}<p class="secondary">Нет заданий по выбранным условиям.</p>
   {:else}<div class="table-scroll"><table class="compact-table"><thead><tr><th>Задание</th><th>Хранилище</th><th>Расписание</th><th>Состояние</th><th>Действия</th></tr></thead><tbody>
    {#each visibleJobs as j(j.id)}<tr><td><strong>{j.name}</strong><small class="subline"><button class="text-button" onclick={()=>void goToSource(j.source_id)}>{j.source_name}</button></small></td>
     <td>{storages.find(s=>s.id===j.repository_id)?.name??j.repository_id}</td>
     <td class="wrap-cell">{scheduleText(j.schedule)}<small class="subline">Следующий: {j.enabled?fmt(j.next_run):'—'}</small>{#if j.retention_enabled}<small class="subline">Политика хранения включена</small>{/if}</td>
     <td>
      <span class:muted={!j.enabled} class:active-state={j.running} class:warn-state={j.enabled&&!j.running&&(!!j.next_retry||j.manual_queued||j.reconciling)} class:good-state={j.enabled&&!j.running&&!j.operation_id&&!j.manual_queued} class="status">{jobState(j)}</span>
      {#if j.attempt}<small class="subline">Попытка {j.attempt} из {j.retry_count+1}</small>{/if}
      {#if j.next_retry}
       <small class="subline">{failureText(j.wait_reason||'')}</small>
       <small class="subline">Повтор {fmt(j.next_retry)}</small>
      {/if}
      {#if j.running&&activeRun(j)}
       <small class="subline">Выполняется: {elapsed(activeRun(j)!.started_at)}</small>
      {/if}
     </td>
     <td class="action-cell"><div class="row-actions">
      <button class="outline" onclick={()=>void goToSource(j.source_id)}>{copyButtonLabel(j.source_id)}</button>
      {#if canConfigure||canRun}<ActionMenu label={'Другие действия · '+j.name}>
      {#if canRun}
       {#if j.next_retry}
        <button class="text-button" onclick={()=>void changeRetry(j,false)} disabled={busy||!j.enabled}><NavIcon name="retry" size={16}/>Повторить сейчас</button>
       {:else}
        <button class="text-button" onclick={()=>void jobAction(j.id,'run')} disabled={busy||!j.enabled||j.running||j.manual_queued||!!j.operation_id}><NavIcon name="play" size={16}/>Запустить сейчас</button>
       {/if}
      {/if}
      {#if canConfigure}<button class="text-button" onclick={()=>beginEditJob(j)} disabled={busy||j.running||!!j.operation_id}><NavIcon name="edit" size={16}/>Изменить</button>
       <button class="text-button" onclick={()=>navigatePath('/jobs/'+encodeURIComponent(j.id)+'/retention')} disabled={busy}><NavIcon name="settings" size={16}/>Политика хранения</button>
      {/if}
       {#if canRun&&j.next_retry}<button class="text-button" onclick={()=>void changeRetry(j,true)} disabled={busy}><NavIcon name="cancel" size={16}/>Отменить ожидающий повтор</button>{/if}
       {#if canConfigure}<button class="text-button" onclick={()=>void jobAction(j.id,j.enabled?'pause':'resume')} disabled={busy} ><NavIcon name={j.enabled?'pause':'play'} size={16}/>{j.enabled?'Пауза':'Включить'}</button>{/if}
      </ActionMenu>{/if}</div></td>
    </tr>{/each}</tbody></table></div>{/if}
  </section>
  {/if}
 {:else if section==='storages'}
  <StoragePane onCreated={refresh} {canConfigure} {canRun} {route} {navigatePath} {backTo} registerGuard={setStorageGuard}/>
 {:else if section==='runs'}
  <section class="detail-card">
   {#if runs.length===0}<div class="empty-state"><strong>Журнал пуст</strong><p>Результаты запусков появятся здесь.</p></div>
   {:else}<div class="table-scroll"><table><thead><tr><th>Начало</th><th>Задание</th><th>Результат</th><th>Завершение</th><th>Длительность</th><th>Подробности</th></tr></thead><tbody>
    {#each runs as r(r.id)}
     <tr>
      <td>{fmt(r.started_at)}</td>
      <td>{jobs.find(j=>j.id===r.task_id)?.name??r.task_id.slice(0,8)}
       {#if r.operation_id}<small class="subline" title={r.operation_id}>Операция {r.operation_id.slice(0,8)} · попытка {r.attempt}</small>{/if}
      </td>
      <td><span class={'status '+runTone(r.state)}>{stateLabel(r.state)}</span></td>
      <td>{fmt(r.finished_at??'')}</td>
      <td>{runDuration(r)}</td>
      <td class="run-detail">
       {#if r.failure_code}
        {@render runFailure(r)}
       {/if}
       {#if r.operation_failure==='retry_exhausted'||r.operation_failure==='retry_cancelled'}
        <small class="subline">{failureText(r.operation_failure)}</small>
       {/if}
       {#if r.snapshot_id&&(r.state==='completed'||r.operation_state==='completed')}
        {#if r.attempt>1||r.state!=='completed'}<small class="subline">Копирование завершено после сбоя</small>{/if}
        <button class="text-button" onclick={()=>void openRunSnapshot(r.snapshot_id!)}>Открыть снимок</button>
       {/if}
       {#if r.next_retry&&!r.snapshot_id&&r.operation_state==='waiting'}
        <small class="subline">Следующий повтор {fmt(r.next_retry)}</small>
       {/if}
      </td>
     </tr>
    {/each}
   </tbody></table></div>{/if}
  </section>
 {:else if section==='history'}
  {@render snapshotList(true)}
 {/if}
<dialog class="run-error-dialog" bind:this={errorDialog} aria-labelledby="run-error-title" onclose={()=>{errorRun=null;copiedError='';}}>
 {#if errorRun}<h2 id="run-error-title">Подробности ошибки</h2><pre>{runErrorText(errorRun)}</pre><p class="secondary">Показана сохранённая безопасная диагностика. Сырой stderr и секреты в журнал запусков не записываются.</p>
 <div class="form-actions"><button class="outline" onclick={()=>void copyRunError()}>Копировать</button><button class="primary" onclick={()=>errorDialog.close()}>Закрыть</button></div>{#if copiedError}<p role="status">{copiedError}</p>{/if}{/if}
 </dialog>
</section>

<style>
 .work-area{display:grid;gap:22px}
 .workspace-header{display:flex;justify-content:space-between;align-items:flex-end;gap:20px;margin-bottom:3px}
 .workspace-header h1{margin:7px 0 6px}
 .heading-actions,.form-actions,.quick-links{display:flex;flex-wrap:wrap;gap:9px;align-items:center}
 .metrics{display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:15px}
 .metric{background:#fff;border:1px solid var(--line);border-radius:15px;padding:22px;display:flex;flex-direction:column;gap:11px;box-shadow:var(--shadow)}
 .metric span{font-size:13px;color:var(--muted);font-weight:600}
 .metric strong{font-size:31px;line-height:1.2;letter-spacing:-.04em}
 .metric small{font-size:12px;color:var(--muted)}
 .two-column{display:grid;grid-template-columns:1fr 1fr;gap:18px;align-items:start}
 .section-head{display:flex;align-items:center;justify-content:space-between;gap:18px;flex-wrap:wrap;margin-bottom:17px}
 .section-head h2{margin:0}
 .count{font-size:12px;font-weight:700;color:var(--muted);border:1px solid var(--line);padding:3px 8px;border-radius:20px;vertical-align:middle;margin-left:5px}
 .form-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:16px}
 .form-grid label{display:flex;flex-direction:column;gap:8px;font-weight:600;font-size:13px;color:var(--text)}
 .form-grid .full,.form-actions,.full{grid-column:1/-1}
 .form-actions{margin-top:7px}
 .field-label{display:block;font-weight:600;font-size:13px;margin-bottom:10px}
 .schedule-heading{padding-top:7px;border-top:1px solid var(--line)}
 .schedule-heading h3{margin:0 0 5px;font-size:16px}
 .schedule-heading p{margin:0}
 .preview-block{display:grid;gap:10px;justify-items:start}
 .preview-list{display:flex;gap:8px;flex-wrap:wrap}
 .preview-list span{border:1px solid #d5e1f5;border-radius:7px;background:#f5f9ff;padding:7px 11px;font-size:12px;color:#305c98}
 .weekday-picker{display:flex;flex-wrap:wrap;gap:8px}
 .weekday-picker label{display:flex;flex-direction:row;align-items:center;gap:7px;border:1px solid var(--line);padding:10px;border-radius:9px;cursor:pointer}
 .weekday-picker input{width:auto}
 .empty-state{padding:34px 18px;display:flex;flex-direction:column;align-items:center;gap:10px;text-align:center;color:var(--text)}
 .empty-state strong{font-size:16px}
 .empty-state p{color:var(--muted);margin:0 0 8px}
 .compact-list{display:grid}
 .compact-row{padding:14px 0;border-bottom:1px solid var(--line);display:flex;justify-content:space-between;gap:14px;align-items:center}
 .compact-row:last-child{border-bottom:0}
 .compact-row div{min-width:0;display:grid;gap:6px}
 .compact-row strong{font-size:13px;overflow-wrap:anywhere}
 .compact-row small,.subline{font-size:12px;color:var(--muted);display:block;margin-top:5px}
 .type-label{font-weight:650;color:#3c5f89}
 .wrap-cell{max-width:360px;min-width:120px;white-space:normal;overflow-wrap:anywhere;font-size:12px;color:var(--muted)}
 .action-cell{white-space:nowrap;text-align:right}
 .action-cell button+button{margin-left:10px}
 .helper{font-size:12px;color:var(--muted)}
 .run-detail{min-width:145px;white-space:normal}
 .status{display:inline-flex;align-items:center;white-space:nowrap;border-radius:7px;padding:5px 10px;color:#fff;background:#48576e;font-size:11px;font-weight:750}
 .status.muted{background:#48576e}
 .status.error-state{background:#a22230}
 .status.good-state{background:#146541}
 .status.warn-state{background:#865010}
 .status.active-state{background:#2252a0}
 .danger-text{color:#a22230}
 @media(max-width:1100px){.metrics{grid-template-columns:repeat(2,minmax(0,1fr))}.two-column{grid-template-columns:1fr}}
 @media(max-width:700px){.workspace-header{align-items:flex-start;flex-direction:column}.metrics{grid-template-columns:repeat(2,minmax(0,1fr))}.form-grid{grid-template-columns:1fr}.metric{padding:15px}}

 .snapshot-filters{display:flex;flex-wrap:wrap;gap:.8rem;align-items:end;margin-bottom:1rem}
 .snapshot-filters label{min-width:8rem;flex:1}
 .source-fields{display:contents}
 .form-grid .clear-password{display:flex;flex-direction:row;align-items:center}
 .clear-password input{width:auto}
 .list-filters{display:flex;flex-wrap:wrap;gap:12px;align-items:end;margin-bottom:16px}
 .list-filters label{display:grid;gap:5px;font-size:12px;min-width:120px;flex:1}
 .list-filters label:first-child{min-width:min(100%,210px);flex:2}
 .run-error-dialog{width:min(660px,calc(100vw - 32px));max-height:85vh;border:1px solid var(--line);border-radius:14px;padding:24px;color:var(--text);background:white}
 .run-error-dialog::backdrop{background:#12203988}
 .run-error-dialog pre{white-space:pre-wrap;overflow-wrap:anywhere;line-height:1.55;padding:14px;background:#f4f6fb;border-radius:8px;font-size:12px}
 .run-failure{display:flex;align-items:center;gap:6px;white-space:normal}
 .run-info{display:inline-flex;align-items:center;justify-content:center;min-height:30px;padding:5px 7px}
 .row-actions{display:flex;align-items:center;justify-content:flex-end;gap:8px;flex-wrap:wrap}
 .copy-icon{display:inline-flex;align-items:center;gap:7px;min-height:32px;padding:5px 9px}
 .source-table td:not(:first-child),.source-table th:not(:first-child){text-align:center;vertical-align:middle;white-space:nowrap}
 .source-table td.action-cell{min-width:64px}
 .source-table td{padding-top:10px;padding-bottom:10px}
 .compact-table th{position:sticky;top:0;z-index:1}
 .table-scroll:has(.compact-table){overflow:auto}
 .compact-table th,.compact-table td{white-space:normal;vertical-align:top}
 .compact-table td:first-child{min-width:150px;overflow-wrap:anywhere}
 .compact-table td.action-cell{min-width:135px}
 .compact-table .outline{white-space:normal}
 .source-tabs{flex-wrap:wrap;margin-top:1rem}
 .source-metrics .metric strong{font-size:clamp(16px,2vw,24px);overflow-wrap:anywhere}
 .source-metrics .metric small .status{color:#fff;font-size:11px;white-space:normal}
</style>


{#snippet snapshotList(global:boolean)}
 <section class="detail-card">
  {#if !global}<div class="section-head"><h2>Снимки <span class="count">{snapshotTotal}</span></h2></div>{/if}
  <div class="snapshot-filters">
   {#if global}<label>Источник<select value={historySource} onchange={(e)=>{historySource=e.currentTarget.value;applyFilters();}}><option value="">Все источники</option>{#each sources as s(s.id)}<option value={s.id}>{s.name}</option>{/each}</select></label>{/if}
   <label>Хранилище<select value={repositoryFilter} onchange={(e)=>{repositoryFilter=e.currentTarget.value;applyFilters();}}><option value="">Все хранилища</option>{#each storages as st(st.id)}<option value={st.id}>{st.name}</option>{/each}</select></label>
   <label>Целостность<select value={verificationFilter} onchange={(e)=>{verificationFilter=e.currentTarget.value;applyFilters();}}><option value="">Все</option><option value="verified">Проверено</option><option value="unverified">Требует проверки</option></select></label>
   <label>С даты<input type="date" value={dateFrom} onchange={(e)=>{dateFrom=e.currentTarget.value;applyFilters();}}/></label>
   <label>По дату<input type="date" value={dateTo} onchange={(e)=>{dateTo=e.currentTarget.value;applyFilters();}}/></label>
   <label>Сортировка<select value={sortOrder} onchange={(e)=>{sortOrder=e.currentTarget.value;applyFilters();}}><option value="desc">Сначала новые</option><option value="asc">Сначала старые</option></select></label>
   {#if global}<label>Группировка<select value={groupSources?"source":""} onchange={(e)=>{groupSources=e.currentTarget.value==="source";applyFilters();}}><option value="">Нет</option><option value="source">По источникам</option></select></label>{/if}
   <button class="outline" onclick={()=>{historySource='';resetFilters();snapshots=[];snapshotTotal=0;void refreshSnapshots();}}>Сбросить</button>
  </div>
  {#if snapshotError}<div class="error" role="alert">{snapshotError}</div>
  {:else if snapshotLoading&&snapshots.length===0}<p>Загрузка копий…</p>
  {:else if !snapshots.length}<div class="empty-state"><strong>Нет резервных копий по выбранным условиям</strong></div>
  {:else}
   <div class="table-scroll"><table><thead><tr><th>Дата</th>{#if global}<th>Источник</th>{/if}<th>Хранилище</th><th>Длительность</th><th>Целостность при записи</th><th>Пробное восстановление</th><th></th></tr></thead><tbody>
   {#each snapshots as s(s.id)}<tr><td>{fmt(s.created_at)}{#if s.partial_deletion}<small class="subline"><span class="status warn-state">Удаление не завершено</span></small>{/if}{#if s.pinned}<small class="subline"><span class="status good-state">Закреплён</span></small>{/if}{#if s.consistency==='metadata_incremental'}<small class="subline" title="Целостность сохранённых данных не подтверждает свежесть источника">Инкрементальный по метаданным</small>{/if}</td>{#if global}<td><strong>{s.source_name}</strong></td>{/if}<td>{storageName(s.repository_id)}<small class="subline">{storages.find(st=>st.id===s.repository_id)?.status==='available'?'Доступно при последней проверке':storages.find(st=>st.id===s.repository_id)?'Недоступно или не проверено':'Состояние неизвестно'}</small></td><td>{formatDuration(s.duration_ms)}</td><td><span class:good-state={s.verification==='data_sha256_verified'} class:warn-state={s.verification!=='data_sha256_verified'} class="status">{s.verification==='data_sha256_verified'?'Проверено':'Требует проверки'}</span></td><td>{#if s.can_test_restore}<span class={'check-badge '+checkTone(s.restore_check.state)} title={s.restore_check.finished_at?checkDate(s.restore_check.finished_at):''}>{restoreCheckLabel(s.restore_check.state)}</span>{:else}<span class="secondary">Для файловых источников</span>{/if}</td><td><div class="row-actions">{#if canRun}<button class="outline" disabled={busy||snapshotLoading||s.partial_deletion} title={s.partial_deletion?'Сначала завершите ранее начатое удаление ротацией':''} aria-label={(s.pinned?'Открепить':'Закрепить')+' снимок '+s.id} onclick={()=>void togglePin(s)}>{(s.pinned?'Открепить':'Закрепить')}</button>{/if}<button class="outline" disabled={busy||snapshotLoading} onclick={()=>void showSnapshot(s)}>Открыть снимок</button></div></td></tr>{/each}
   </tbody></table></div>
   <div class="heading-actions"><button class="outline" disabled={page===0||snapshotLoading} onclick={()=>movePage(page-1)}>Назад</button><span>{page*pageSize+1}–{Math.min((page+1)*pageSize,snapshotTotal)} из {snapshotTotal}</span><button class="outline" disabled={(page+1)*pageSize>=snapshotTotal||snapshotLoading} onclick={()=>movePage(page+1)}>Далее</button></div>
  {/if}
 </section>
{/snippet}

{#snippet sortControl()}<label>Сортировка<select bind:value={listOrder}><option value="asc">Название А–Я</option><option value="desc">Название Я–А</option></select></label>{/snippet}

{#snippet runFailure(r:Run)}<span class="run-failure">{failureText(r.failure_code||'')}<button class="outline run-info" type="button" aria-label="Подробности ошибки" title="Подробности ошибки" onclick={()=>showRunError(r)}><NavIcon name="info" size={17}/></button></span>{/snippet}
