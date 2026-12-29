<script lang="ts">
 import {onMount} from 'svelte';
 import {journalState,type Navigate} from './navigation';
 import {formatDuration} from './duration';
 import {failureText} from './failure';
 import NavIcon from './NavIcon.svelte';

 type Job={id:string;name:string};
 type Source={id:string;name:string};
 type Storage={id:string;name:string};
 type RetentionItem={snapshot_id:string;state:string;detail?:string};
 type Item={
  id:string;type:string;kind?:string;state:string;trigger:string;operation_id?:string;
  job_id?:string;job_name?:string;source_id?:string;source_name?:string;repository_id?:string;repository_name?:string;
  created_at:string;started_at?:string;finished_at?:string;duration_ms?:number;next_attempt_at?:string;attempts?:number;retry_pending?:boolean;
  detail?:string;failure_code?:string;failure_reason?:string;
  planned_delete?:number;deleted_count?:number;not_deleted?:number;skipped_count?:number;failed_count?:number;items?:RetentionItem[];
  reported_blobs:number|null;reported_size:string|null;origin?:string;retention_run_id?:string;retention_job_id?:string;prune_run_id?:string;prune_state?:string;prune_reported_blobs:number|null;prune_reported_size:string|null;prune_attempts?:number;
  snapshot_id?:string;snapshot_available?:boolean;selection?:string;files?:number;bytes?:number;progress?:number;notes?:string;
 };
 type Page={items:Item[];total:number;limit:number;offset:number};
 let {jobs,sources,storages,navigatePath}:{jobs:Job[];sources:Source[];storages:Storage[];navigatePath:Navigate}=$props();
 const pageSize=25;
 let typeFilter=$state(journalState.type);
 let stateFilter=$state(journalState.state);
 let fromDate=$state(journalState.from);
 let toDate=$state(journalState.to);
 let jobID=$state(journalState.job);
 let sourceID=$state(journalState.source);
 let storageID=$state(journalState.storage);
 let sortValue=$state(journalState.sort);
 let page=$state(journalState.page);
 let items=$state<Item[]>([]);
 let total=$state(0);
 let loading=$state(false);
 let error=$state('');
 let requestSeq=0;
 let controller=new AbortController();
 let errorItem=$state<Item|null>(null);
 let errorDialog:HTMLDialogElement;
 let copiedError=$state('');
 function showError(item:Item){errorItem=item;copiedError='';errorDialog?.showModal();}
 function errorText(item:Item){
  return [
   'Операция: '+typeLabel(item.type,item.kind),
   item.job_name?'Задание: '+item.job_name:'',
   item.source_name?'Источник: '+item.source_name:'',
   item.repository_name?'Хранилище: '+item.repository_name:'',
   'Начало: '+fmt(item.started_at??item.created_at),
   item.operation_id?'Операция ID: '+item.operation_id:'',
   item.attempts?'Попытка: '+item.attempts:'',
   'Состояние: '+stateLabel(item),
   item.failure_code?'Код: '+item.failure_code:'',
   'Причина: '+(item.failure_reason||item.detail||failureText(item.failure_code??'')),
   item.notes?'Ожидания, повторы и unlock:\n'+item.notes:''
  ].filter(Boolean).join('\n');
 }
 async function copyError(){if(!errorItem)return;try{await navigator.clipboard.writeText(errorText(errorItem));copiedError='Скопировано';}catch{copiedError='Не удалось скопировать. Выделите текст вручную.';}}

 function syncState(){
  Object.assign(journalState,{type:typeFilter,state:stateFilter,from:fromDate,to:toDate,job:jobID,source:sourceID,storage:storageID,sort:sortValue,page});
 }
 function sortParts():{sort:string;order:string}{
  switch(sortValue){
   case 'time_asc': return {sort:'time',order:'asc'};
   case 'type': return {sort:'type',order:'asc'};
   case 'state': return {sort:'state',order:'asc'};
   case 'duration_desc': return {sort:'duration',order:'desc'};
   case 'duration_asc': return {sort:'duration',order:'asc'};
   default: return {sort:'time',order:'desc'};
  }
 }
 async function load(){
  const seq=++requestSeq;
  const {sort,order}=sortParts();
  const q=new URLSearchParams({limit:String(pageSize),offset:String(page*pageSize),sort,order});
  if(typeFilter)q.set('type',typeFilter);
  if(stateFilter)q.set('state',stateFilter);
  if(jobID)q.set('job_id',jobID);
  if(sourceID)q.set('source_id',sourceID);
  if(storageID)q.set('repository_id',storageID);
  if(fromDate)q.set('from',new Date(fromDate+'T00:00:00').toISOString());
  if(toDate){const end=new Date(toDate+'T00:00:00');end.setDate(end.getDate()+1);q.set('to',end.toISOString());}
  loading=true;
  try{
   const response=await fetch('/api/v1/backup/journal?'+q,{credentials:'same-origin',signal:controller.signal});
   const body:unknown=await response.json().catch(()=>null);
   if(!response.ok)throw new Error(body&&typeof body==='object'&&'error' in body?String((body as {error:unknown}).error):'HTTP '+response.status);
   if(seq!==requestSeq)return;
   const result=body as Page;
   items=result.items??[];total=result.total??0;error='';
   if(page>0&&page*pageSize>=total){page=Math.max(0,Math.ceil(total/pageSize)-1);syncState();void load();}
  }catch(e){
   if(!controller.signal.aborted&&seq===requestSeq){error=e instanceof Error?e.message:'Журнал выполнения недоступен';items=[];total=0;}
  }finally{if(seq===requestSeq)loading=false;}
 }
 function applyFilters(){page=0;syncState();void load();}
 function movePage(next:number){if(next<0)return;page=next;syncState();void load();}
 function resetFilters(){
  typeFilter='';stateFilter='';fromDate='';toDate='';jobID='';sourceID='';storageID='';sortValue='time_desc';page=0;
  syncState();void load();
 }
 function typeLabel(type:string,kind?:string){
  if(type==='check')return kind==='data'?'Проверка всех данных':'Проверка метаданных';
  if(type==='restore')return kind==='restore'?'Пробное восстановление':'Восстановление в новый каталог';
  return ({backup:'Копирование',retention:'Ротация',prune:'Prune',check:'Проверка хранилища'} as Record<string,string>)[type]??type;
 }
 function stateLabel(item:Item){
  if(item.type==='prune'&&item.state==='failed'&&item.retry_pending)return 'Ошибка · ожидает повтора';
  return ({waiting:'Ожидает',running:'Выполняется',partial:'Частично',passed:'Успех',failed:'Ошибка',interrupted:'Прервано',cancelled:'Отменено'} as Record<string,string>)[item.state]??item.state;
 }
 function stateTone(item:Item){
  if(item.state==='passed')return 'good-state';
  if(item.state==='failed')return 'error-state';
  if(item.state==='interrupted'||item.state==='partial')return 'warn-state';
  if(item.state==='running')return 'active-state';
  if(item.state==='waiting')return 'warn-state';
  return 'muted';
 }
 function triggerLabel(item:Item){
  if(item.type==='prune'){
   if(item.origin==='retention')return 'Автоматически после ротации';
   if(item.origin==='upgrade')return 'Автоматически после обновления с 0.8.0';
  }
  if(item.trigger==='manual')return 'Вручную';
  if(item.trigger==='scheduled')return 'По расписанию';
  return 'Не указан';
 }
 function retentionItemLabel(state:string){
  return ({planned:'Запланирован',marker_removed:'Манифест удалён',restic_removed:'Данные Restic удалены',done:'Удалён',skipped:'Пропущен',failed:'Ошибка'} as Record<string,string>)[state]??state;
 }
 function pruneStateLabel(state:string){
  return ({queued:'в очереди',running:'выполняется',passed:'завершён',failed:'ошибка',interrupted:'прервано'} as Record<string,string>)[state]??(state||'—');
 }
 function fmt(value?:string){if(!value)return '—';const d=new Date(value);return Number.isNaN(d.getTime())?'—':d.toLocaleString('ru-RU',{dateStyle:'short',timeStyle:'short'});}
 function duration(item:Item){
  if(item.duration_ms!==undefined&&item.duration_ms!==null)return formatDuration(item.duration_ms);
  if(item.started_at&&!item.finished_at){const elapsed=Date.now()-new Date(item.started_at).getTime();return elapsed>0?formatDuration(elapsed):'—';}
  return '—';
 }
 const byteNumber=new Intl.NumberFormat('ru-RU');
 function pruneReportLabel(blobs:number|null|undefined,size:string|null|undefined){
  if(blobs===null||blobs===undefined||!size)return 'Restic prune: объём обработанных данных неизвестен';
  return 'Restic prune: обработано '+byteNumber.format(blobs)+' блобов / '+size+' (логический объём, не гарантирует освобождение места на диске)';
 }
 function filterChanged(){applyFilters();}
 onMount(()=>{
  void load();
  const poll=setInterval(()=>{if(!loading&&!document.hidden)void load();},5000);
  return ()=>{clearInterval(poll);controller.abort();syncState();};
 });
</script>

<section class="detail-card journal-card">
 <div class="journal-filters">
  <label>Тип операции<select aria-label="Тип операции" bind:value={typeFilter} onchange={filterChanged}>
   <option value="">Все типы</option><option value="backup">Копирование</option><option value="retention">Ротация</option><option value="prune">Prune</option><option value="check">Проверки хранилища</option><option value="restore">Восстановление</option>
  </select></label>
  <label>Состояние<select aria-label="Состояние" bind:value={stateFilter} onchange={filterChanged}>
   <option value="">Все состояния</option><option value="waiting">Ожидает</option><option value="running">Выполняется</option><option value="partial">Частично</option><option value="passed">Успех</option><option value="failed">Ошибка</option><option value="interrupted">Прервано</option><option value="cancelled">Отменено</option>
  </select></label>
  <label>Задание<select aria-label="Задание" bind:value={jobID} onchange={filterChanged}><option value="">Все задания</option>{#each jobs as job(job.id)}<option value={job.id}>{job.name}</option>{/each}</select></label>
  <label>Источник<select aria-label="Источник" bind:value={sourceID} onchange={filterChanged}><option value="">Все источники</option>{#each sources as source(source.id)}<option value={source.id}>{source.name}</option>{/each}</select></label>
  <label>Хранилище<select aria-label="Хранилище" bind:value={storageID} onchange={filterChanged}><option value="">Все хранилища</option>{#each storages as storage(storage.id)}<option value={storage.id}>{storage.name}</option>{/each}</select></label>
  <label>С даты<input aria-label="С даты" type="date" bind:value={fromDate} onchange={filterChanged}/></label>
  <label>По дату<input aria-label="По дату" type="date" bind:value={toDate} onchange={filterChanged}/></label>
  <label>Сортировка<select aria-label="Сортировка" bind:value={sortValue} onchange={filterChanged}>
   <option value="time_desc">Время: сначала новые</option><option value="time_asc">Время: сначала старые</option><option value="type">Тип операции</option><option value="state">Состояние</option><option value="duration_desc">Длительность: сначала длительные</option><option value="duration_asc">Длительность: сначала короткие</option>
  </select></label>
  <button class="outline" type="button" onclick={resetFilters} disabled={loading}>Сбросить</button>
 </div>
 {#if error}<div class="error" role="alert">{error}</div>{/if}
 {#if loading&&items.length===0}<p class="secondary" role="status">Загрузка журнала выполнения…</p>
 {:else if items.length===0}<div class="empty-state"><strong>Записей по выбранным условиям нет</strong><p>Здесь появится история копирования, ротации, prune, проверок и восстановления.</p></div>
 {:else}
  <div class="table-scroll"><table class="journal-table"><thead><tr><th>Начало</th><th>Тип</th><th>Задание · источник · хранилище</th><th>Способ</th><th>Состояние</th><th>Длительность</th><th>Итог и подробности</th></tr></thead><tbody>
   {#each items as item(item.type+':'+item.id)}
    <tr>
     <td class="wrap-cell">{fmt(item.started_at??item.created_at)}{#if item.finished_at}<small class="subline">Завершено {fmt(item.finished_at)}</small>{:else if item.next_attempt_at}<small class="subline">Повтор {fmt(item.next_attempt_at)}</small>{/if}</td>
     <td class="wrap-cell"><strong>{typeLabel(item.type,item.kind)}</strong>{#if item.operation_id}<small class="subline" title={item.operation_id}>Операция {item.operation_id.slice(0,8)}{#if item.attempts&&item.attempts>1} · попытка {item.attempts}{/if}</small>{:else if item.attempts&&item.attempts>1}<small class="subline">Попыток: {item.attempts}</small>{/if}</td>
     <td class="wrap-cell">
      {#if item.job_name}<strong>{item.job_name}</strong>{:else if item.job_id}<strong><code title={item.job_id}>{item.job_id}</code></strong>{:else if item.source_name}<strong>{item.source_name}</strong>{:else if item.source_id}<strong><code title={item.source_id}>{item.source_id}</code></strong>{:else if item.repository_name}<strong>{item.repository_name}</strong>{:else if item.repository_id}<strong><code title={item.repository_id}>{item.repository_id}</code></strong>{:else}<span class="secondary">—</span>{/if}
      {#if item.source_id && (item.source_name || item.source_id!==item.job_id)}<small class="subline">{item.source_name || item.source_id}</small>{/if}
      {#if item.repository_id || item.repository_name}<small class="subline">{item.repository_name || item.repository_id}</small>{/if}
     </td>
     <td class="wrap-cell">{triggerLabel(item)}</td>
     <td><span class={'status '+stateTone(item)}>{stateLabel(item)}</span>{#if item.retry_pending&&item.next_attempt_at}<small class="subline">Повтор {fmt(item.next_attempt_at)}</small>{/if}</td>
     <td>{duration(item)}</td>
     <td class="run-detail">
      {#if item.type==='retention'}
       <span class="metric-line">Запланировано: {item.planned_delete??0} · удалено: {item.deleted_count??0} · не удалено: {item.not_deleted??0}</span>
       {#if item.skipped_count||item.failed_count}<small class="subline">Пропущено: {item.skipped_count??0} · ошибок: {item.failed_count??0}</small>{/if}
       {#if item.detail}<p class="run-detail-text">{item.detail}</p>{/if}
       {#if item.items&&item.items.length>0}
        <details><summary>Точные снимки ({item.items.length})</summary>
         <ul class="journal-items">{#each item.items as entry(entry.snapshot_id)}<li><code>{entry.snapshot_id}</code> · {retentionItemLabel(entry.state)}{#if entry.detail} · {entry.detail}{/if}</li>{/each}</ul>
        </details>
       {/if}
       {#if item.prune_run_id}
        <div class="linked-maintenance">
         <small title="Показатели Restic prune — логический объём данных, обработанных prune; не означает освобождённое место на диске">Очистка (prune): <strong>{pruneStateLabel(item.prune_state??'')}</strong> · {pruneReportLabel(item.prune_reported_blobs,item.prune_reported_size)}{#if item.prune_attempts&&item.prune_attempts>1} · попыток {item.prune_attempts}{/if}</small>
         {#if item.repository_id && storages.some(storage=>storage.id===item.repository_id)}<button class="text-button" type="button" onclick={()=>navigatePath('/storages/'+encodeURIComponent(item.repository_id!)+'/checks')}>Проверки хранилища</button>{/if}
        </div>
       {/if}
      {:else if item.type==='prune'}
       <span class="metric-line" title="Показатели Restic prune — логический объём данных, обработанных prune; не означает освобождённое место на диске"><strong>{pruneReportLabel(item.reported_blobs,item.reported_size)}</strong></span>
       {#if item.detail}<p class="run-detail-text">{item.detail}</p>{/if}
       {#if item.retention_run_id}
        <small class="subline">Связана с ротацией <code title={item.retention_run_id}>{item.retention_run_id.slice(0,12)}</code>{#if item.retention_job_id && jobs.some(job=>job.id===item.retention_job_id)} <button class="text-button" type="button" onclick={()=>navigatePath('/jobs/'+encodeURIComponent(item.retention_job_id!)+'/retention')}>Политика хранения</button>{:else if item.retention_job_id} · задание <code title={item.retention_job_id}>{item.retention_job_id}</code>{/if}</small>
       {/if}
      {:else if item.type==='check'||item.type==='restore'}
       {#if item.snapshot_id}<small class="subline">Снимок <code title={item.snapshot_id}>{item.snapshot_id.slice(0,12)}</code>{#if !item.snapshot_available} · отсутствует в текущем каталоге{/if}{#if item.selection} · путь <code>{item.selection}</code>{/if}</small>{/if}
       {#if item.files!==undefined}<small class="subline">Файлов: {byteNumber.format(item.files??0)} · байт: {byteNumber.format(item.bytes??0)}</small>{/if}
       {#if item.detail}<p class="run-detail-text">{item.detail}</p>{/if}
       {#if item.snapshot_id&&item.snapshot_available&&item.state==='passed'}<button class="text-button" type="button" onclick={()=>navigatePath('/history/'+encodeURIComponent(item.snapshot_id!))}>Открыть снимок</button>{/if}
      {:else}
       {#if item.failure_code}
        <span class="run-failure">{failureText(item.failure_code)}<button class="outline run-info" type="button" aria-label="Подробности ошибки" title="Подробности ошибки" onclick={()=>showError(item)}><NavIcon name="info" size={17}/></button></span>
       {:else if item.failure_reason}<p class="run-detail-text">{item.failure_reason}</p>{:else if item.detail}<p class="run-detail-text">{item.detail}</p>{/if}
       {#if item.snapshot_id&&item.snapshot_available&&item.state==='passed'}<button class="text-button" type="button" onclick={()=>navigatePath('/history/'+encodeURIComponent(item.snapshot_id!))}>Открыть снимок</button>{/if}
      {/if}
      {#if item.notes}<details class="journal-notes"><summary>Ожидания, повторы и unlock</summary><pre>{item.notes}</pre></details>{/if}
     </td>
    </tr>
   {/each}
  </tbody></table></div>
  <div class="pagination">
   <button class="outline" type="button" disabled={page===0||loading} onclick={()=>movePage(page-1)}>Назад</button>
   <span>{total===0?'0':(page*pageSize+1)+'–'+Math.min((page+1)*pageSize,total)} из {total}</span>
   <button class="outline" type="button" disabled={(page+1)*pageSize>=total||loading} onclick={()=>movePage(page+1)}>Далее</button>
  </div>
 {/if}
</section>
<dialog class="run-error-dialog" bind:this={errorDialog} aria-labelledby="journal-error-title" onclose={()=>{errorItem=null;copiedError='';}}>
 {#if errorItem}<h2 id="journal-error-title">Подробности ошибки</h2><pre>{errorText(errorItem)}</pre><p class="secondary">Показана сохранённая безопасная диагностика. Сырой stderr, внутренние пути и команды Restic в журнал не записываются.</p>
 <div class="form-actions"><button class="outline" type="button" onclick={()=>void copyError()}>Копировать</button><button class="primary" type="button" onclick={()=>errorDialog.close()}>Закрыть</button></div>{#if copiedError}<p role="status">{copiedError}</p>{/if}{/if}
</dialog>

<style>
 .journal-card{display:grid;gap:14px}
 .journal-filters{display:flex;flex-wrap:wrap;gap:12px;align-items:end}
 .journal-filters label{display:grid;gap:5px;font-size:12px;min-width:130px;flex:1}
 .journal-filters select,.journal-filters input{padding:8px;border:1px solid var(--line);border-radius:7px;background:#fff;color:var(--text);min-width:0}
 .journal-table td{vertical-align:top}
 .metric-line{display:block;font-size:12px;overflow-wrap:anywhere}
 .run-detail-text{white-space:pre-wrap;margin:0 0 5px;overflow-wrap:anywhere;font-size:13px}
 .journal-items{margin:6px 0 0;padding-left:18px;max-height:220px;overflow:auto;font-size:12px}
 .journal-items code{overflow-wrap:anywhere}
 .linked-maintenance{display:grid;gap:3px;margin-top:6px;padding:7px 9px;border:1px solid var(--line);border-radius:7px;background:#f7f9fc;font-size:12px}
 .journal-notes{margin-top:6px;font-size:12px}
 .journal-notes pre{white-space:pre-wrap;overflow-wrap:anywhere;background:#f6f8fb;padding:8px;border-radius:6px;margin:5px 0 0}
 .run-failure{display:flex;align-items:center;gap:6px;white-space:normal;flex-wrap:wrap}
 .run-info{display:inline-flex;align-items:center;justify-content:center;min-height:30px;padding:5px 7px}
 .run-error-dialog{width:min(660px,calc(100vw - 32px));max-height:85vh;border:1px solid var(--line);border-radius:14px;padding:24px;color:var(--text);background:white}
 .run-error-dialog::backdrop{background:#12203988}
 .run-error-dialog pre{white-space:pre-wrap;overflow-wrap:anywhere;line-height:1.55;padding:14px;background:#f4f6fb;border-radius:8px;font-size:12px}
 .pagination{display:flex;align-items:center;justify-content:center;gap:12px;flex-wrap:wrap}
 .journal-card .empty-state{padding:24px 12px;text-align:center;color:var(--muted)}
 @media(max-width:700px){.journal-filters{display:grid;grid-template-columns:1fr}}
</style>
