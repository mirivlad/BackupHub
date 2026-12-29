<script lang="ts">
 import {onMount} from 'svelte';
 import {checkDate} from './verification';

 type Policy={enabled:boolean;keep_last:number;daily_days:number;weekly_weeks:number;monthly_months:number;yearly_years:number;min_age_days:number;timezone:string;schedule_interval_hours:number};
 type PreviewItem={snapshot_id:string;committed_at:string;verification:string;pinned:boolean;action:string;reason:string;reasons?:string[]};
 type Preview={policy:Policy;keep:PreviewItem[];delete:PreviewItem[];excluded?:PreviewItem[];excluded_other_jobs:number};
 type RunItem={snapshot_id:string;committed_at:string;state:string;detail:string};
 type RetentionRun={id:string;job_id:string;repository_id:string;source_id:string;trigger:string;state:string;policy:Policy;created_at:string;started_at?:string;finished_at?:string;next_attempt_at?:string;attempts?:number;planned_delete:number;deleted_count:number;not_deleted?:number;skipped_count?:number;failed_count?:number;detail:string;notes?:string;prune_run_id?:string;prune_state?:string;prune_reported_blobs:number|null;prune_reported_size:string|null;prune_attempts?:number;items:RunItem[]};
 type Status={job_id:string;policy:Policy;next_run?:string;preview:Preview;runs:RetentionRun[];space_warning?:string;last_error?:string};
 let {jobId,jobName,navigatePath}:{jobId:string;jobName:string;navigatePath:(path:string)=>void}=$props();

 let data=$state<Status|null>(null);
 let form=$state<Policy>({enabled:false,keep_last:0,daily_days:0,weekly_weeks:0,monthly_months:0,yearly_years:0,min_age_days:0,timezone:'UTC',schedule_interval_hours:0});
 let preview=$state<Preview|null>(null);
 let previewStale=$state(false);
 let formDirty=$state(false);
 let busy=$state(false);
 let loading=$state(false);
 let saving=$state(false);
 let error=$state('');
 let notice=$state('');
 const controller=new AbortController();

 function csrf(){return decodeURIComponent(document.cookie.split('; ').find(c=>c.startsWith('backuphub_csrf='))?.slice('backuphub_csrf='.length)??'');}
 async function request<T>(path:string,opts:RequestInit={}):Promise<T>{
  const response=await fetch('/api/v1/backup'+path,{...opts,credentials:'same-origin'});
  const body=await response.json().catch(()=>null);
  if(!response.ok)throw new Error(body&&typeof body==='object'&&'error' in body?String((body as {error:unknown}).error):'HTTP '+response.status);
  return body as T;
 }
 function toForm(policy:Policy):Policy{return {...policy};}
 function applyStatus(status:Status,resetForm=true){
  data=status;preview=status.preview;
  if(resetForm){form=toForm(status.policy);formDirty=false;previewStale=false;}
 }
 async function refresh(showLoading=false,resetForm=true){
  if(loading)return;
  if(showLoading)loading=true;
  try{
   const status=await request<Status>('/jobs/'+encodeURIComponent(jobId)+'/retention',{signal:controller.signal});
   applyStatus(status,resetForm);
  }catch(e){
   if(!controller.signal.aborted)error=e instanceof Error?e.message:'Политика хранения недоступна';
  }finally{loading=false;}
 }
 async function runPreview(){
  busy=true;error='';notice='';
  try{
   preview=await request<Preview>('/jobs/'+encodeURIComponent(jobId)+'/retention/preview',{
    method:'POST',headers:{'Content-Type':'application/json','X-BackupHub-CSRF':csrf()},
    body:JSON.stringify(form),signal:controller.signal
   });
   previewStale=false;notice='Предпросмотр рассчитан для текущих значений формы. Политика ещё не применена.';
  }catch(e){if(!controller.signal.aborted)error=e instanceof Error?e.message:'Не удалось построить предпросмотр';}
  finally{busy=false;}
 }
 async function savePolicy(){
  saving=true;busy=true;error='';notice='';
  try{
   const status=await request<Status>('/jobs/'+encodeURIComponent(jobId)+'/retention',{
    method:'PUT',headers:{'Content-Type':'application/json','X-BackupHub-CSRF':csrf()},
    body:JSON.stringify(form),signal:controller.signal
   });
   applyStatus(status);
   notice=status.policy.enabled?'Политика сохранена. Удаление выполняется только при запуске ротации.':'Политика сохранена в режиме без удаления: все снимки сохраняются.';
  }catch(e){if(!controller.signal.aborted)error=e instanceof Error?e.message:'Политика не сохранена';}
  finally{busy=false;saving=false;}
 }
 async function runRotation(){
  if(!data||!data.policy.enabled)return;
  const count=data.preview.delete.length;
  if(!window.confirm('Запустить ротацию сейчас? Будет удалено снимков: '+count+'. Будут удалены точные снимки из предпросмотра вместе с манифестами Restic. После удаления снимков BackupHub автоматически поставит prune в очередь. Действие необратимо.'))return;
  busy=true;error='';notice='';
  try{
   await request('/jobs/'+encodeURIComponent(jobId)+'/retention/run',{method:'POST',headers:{'X-BackupHub-CSRF':csrf()},signal:controller.signal});
   notice='Ротация поставлена в очередь. Результат появится в истории ниже.';
   await refresh(false,false);
  }catch(e){if(!controller.signal.aborted)error=e instanceof Error?e.message:'Ротация не запущена';}
  finally{busy=false;}
 }
 function runState(run:RetentionRun){return run.state==='passed'&&run.planned_delete>run.deleted_count?'partial':run.state;}
 function stateLabel(state:string){return ({queued:'В очереди',running:'Выполняется',passed:'Завершено',partial:'Частично',failed:'Ошибка',interrupted:'Прервано'} as Record<string,string>)[state]??state;}
 function stateTone(state:string){return state==='passed'?'good-state':state==='queued'||state==='running'?'info-state':'warn-state';}
 function pruneLabel(state?:string){return ({queued:'в очереди',running:'выполняется',passed:'завершён',failed:'ошибка',interrupted:'прервано'} as Record<string,string>)[state??'']??(state||'—');}
 function pruneReportLabel(blobs:number|null|undefined,size:string|null|undefined){if(blobs===null||blobs===undefined||!size)return 'Restic prune: объём обработанных данных неизвестен';return 'Restic prune: обработано '+new Intl.NumberFormat('ru-RU').format(blobs)+' блобов / '+size+' (логический объём, не гарантирует освобождение места на диске)';}
 function itemLabel(state:string){return ({planned:'Запланирован',marker_removed:'Манифест удалён',restic_removed:'Снимок Restic удалён',done:'Удалён',skipped:'Пропущен',failed:'Ошибка'} as Record<string,string>)[state]??state;}
 function triggerLabel(trigger:string){return trigger==='scheduled'?'По расписанию':'Вручную';}
 function verificationLabel(value:string){return value==='data_sha256_verified'?'Проверено при записи':value||'Не проверено';}
 function fmt(value:string){if(!value)return '—';const d=new Date(value);return Number.isNaN(d.getTime())?'—':d.toLocaleString('ru-RU',{dateStyle:'short',timeStyle:'short'});}
 function fmtFull(value:string){if(!value)return '—';const d=new Date(value);return Number.isNaN(d.getTime())?'—':d.toLocaleString('ru-RU',{dateStyle:'medium',timeStyle:'medium'});}
 const activeRun=$derived(!!data?.runs.some(run=>run.state==='queued'||run.state==='running'));
 const runningRun=$derived(!!data?.runs.some(run=>run.state==='running'));

 onMount(()=>{
  void refresh(true);
  const poll=setInterval(()=>{if(!saving&&!busy&&!formDirty)void refresh();},4000);
  return ()=>{clearInterval(poll);controller.abort();};
 });
</script>

<section class="retention-panel">
 <p class="secondary">Задание: <strong>{jobName}</strong>. Политика действует только на снимки этого задания в его текущем хранилище и не затрагивает другие задания и внешние снимки Restic. По умолчанию удаление выключено.</p>
 {#if data?.space_warning}<div class="warning-box" role="status">{data.space_warning}</div>{/if}
 {#if data?.last_error}<div class="error" role="alert">Последняя ошибка обслуживания: {data.last_error}</div>{/if}
 {#if error}<div class="error" role="alert">{error}</div>{/if}
 {#if notice}<div class="notice" role="status">{notice}</div>{/if}

 {#if data}
  {#if runningRun}<p class="warning-box" role="status">Ротация хранения выполняется — изменение политики недоступно до её завершения.</p>{/if}
  <form class="retention-form" onsubmit={(event)=>{event.preventDefault();void savePolicy();}}>
   <label class="retention-toggle full"><input type="checkbox" bind:checked={form.enabled} onchange={()=>{previewStale=true;formDirty=true;}}/> Явно включить удаление по политике хранения</label>
   {#if !form.enabled}
    <p class="helper full">Режим без удаления: все снимки сохраняются независимо от значений ниже. Включите политику, чтобы разрешить удаление.</p>
   {:else}
    <p class="helper full">Перед первым запуском проверьте предпросмотр точных снимков на удаление. При всех нулях сохранится только актуальная и прочие защищённые копии.</p>
   {/if}
   <p class="helper full">Актуальная последняя успешно проверенная копия сохраняется всегда и не расходует квоты исторических снимков; закреплённые снимки защищены всегда. «Дополнительных последних снимков» задаёт число исторических снимков сверх актуального. Правила периодов сохраняют по одному самому свежему пригодному снимку за каждый из N предыдущих календарных периодов и не заполняют пустые периоды; текущий незавершённый период не учитывается.</p>
   <label>Дополнительных последних снимков<input type="number" min="0" max="10000" step="1" required bind:value={form.keep_last} oninput={()=>{previewStale=true;formDirty=true;}}/></label>
   <label>Ежедневных (дней)<input type="number" min="0" max="36500" step="1" required bind:value={form.daily_days} oninput={()=>{previewStale=true;formDirty=true;}}/></label>
   <label>Еженедельных (недель)<input type="number" min="0" max="5200" step="1" required bind:value={form.weekly_weeks} oninput={()=>{previewStale=true;formDirty=true;}}/></label>
   <label>Ежемесячных (месяцев)<input type="number" min="0" max="1200" step="1" required bind:value={form.monthly_months} oninput={()=>{previewStale=true;formDirty=true;}}/></label>
   <label>Ежегодных (лет)<input type="number" min="0" max="200" step="1" required bind:value={form.yearly_years} oninput={()=>{previewStale=true;formDirty=true;}}/></label>
   <label>Не удалять моложе (дней)<input type="number" min="0" max="36500" step="1" required bind:value={form.min_age_days} oninput={()=>{previewStale=true;formDirty=true;}}/></label>
   <label>Часовой пояс<input required maxlength="100" bind:value={form.timezone} placeholder="Europe/Moscow" oninput={()=>{previewStale=true;formDirty=true;}}/></label>
   <label>Плановый запуск каждые (часов)<input type="number" min="0" max="8760" step="1" required bind:value={form.schedule_interval_hours} oninput={()=>{previewStale=true;formDirty=true;}}/></label>
   <p class="helper full">Часовой пояс определяет границы дней, недель (с понедельника), месяцев и лет. Плановый запуск: 0 — только вручную. Ручной запуск и предпросмотр никогда не меняют настройки задания копирования.</p>
   <div class="form-actions full">
    <button type="button" class="outline" disabled={busy} onclick={()=>void runPreview()}>Предпросмотр</button>
    <button type="submit" class="primary" disabled={busy||runningRun}>{saving?'Сохранение…':'Сохранить политику'}</button>
    <button type="button" class="outline" disabled={busy||activeRun||(!data.policy.enabled&&data.preview.delete.length===0)} onclick={()=>void runRotation()}>Запустить ротацию сейчас</button>
   </div>
  </form>

  {#if preview}
   <div class="retention-preview">
    <div class="section-head">
     <h3>Предпросмотр хранения</h3>
     {#if previewStale}<span class="status warn-state">Форма изменена — обновите предпросмотр</span>{/if}
    </div>
    <p class="secondary">Будет удалено: <strong>{preview.delete.length}</strong>. Будет сохранено: <strong>{preview.keep.length}</strong>. {#if preview.excluded_other_jobs>0}Снимков других заданий вне области действия: {preview.excluded_other_jobs}.{/if}</p>
    {#if !preview.policy.enabled && preview.delete.length>0}<p class="notice">Политика выключена, но обнаружено ранее начатое удаление: ручной запуск только безопасно завершит его.</p>
    {:else if !preview.policy.enabled}<p class="notice">Политика выключена: удаление не запланировано.</p>{/if}
    {#if preview.policy.enabled && preview.delete.length===0}<p class="secondary">Текущие условия не требуют удаления снимков.</p>{/if}
    {#if preview.delete.length>0}
     <h4>Будут удалены</h4>
     <div class="table-scroll"><table><thead><tr><th>Снимок</th><th>Дата</th><th>Проверка</th><th>Закреплён</th><th>Причина</th></tr></thead><tbody>
      {#each preview.delete as item(item.snapshot_id)}
       <tr><td><code title={item.snapshot_id}>{item.snapshot_id}</code></td><td>{fmtFull(item.committed_at)}</td><td>{verificationLabel(item.verification)}</td><td>{item.pinned?'Да':'Нет'}</td><td>{item.reason}</td></tr>
      {/each}
     </tbody></table></div>
    {/if}
    {#if preview.excluded && preview.excluded.length>0}
     <details class="keep-details" open><summary>Исключено из политики ({preview.excluded.length})</summary>
      <div class="table-scroll"><table><thead><tr><th>Снимок</th><th>Дата</th><th>Проверка</th><th>Закреплён</th><th>Причина исключения</th></tr></thead><tbody>
       {#each preview.excluded as item(item.snapshot_id)}
        <tr><td><code title={item.snapshot_id}>{item.snapshot_id}</code></td><td>{fmtFull(item.committed_at)}</td><td>{verificationLabel(item.verification)}</td><td>{item.pinned?'Да':'Нет'}</td><td>{item.reason}</td></tr>
       {/each}
      </tbody></table></div>
     </details>
    {/if}
    {#if preview.keep.length>0}
     <details class="keep-details"><summary>Снимки, которые останутся ({preview.keep.length})</summary>
      <div class="table-scroll"><table><thead><tr><th>Снимок</th><th>Дата</th><th>Проверка</th><th>Закреплён</th><th>Сработавшие правила и защиты</th></tr></thead><tbody>
       {#each preview.keep as item(item.snapshot_id)}
        <tr><td><code title={item.snapshot_id}>{item.snapshot_id}</code></td><td>{fmtFull(item.committed_at)}</td><td>{verificationLabel(item.verification)}</td><td>{item.pinned?'Да':'Нет'}</td><td>{#if item.reasons&&item.reasons.length}<ul class="reason-list">{#each item.reasons as reason}<li>{reason}</li>{/each}</ul>{:else}{item.reason}{/if}</td></tr>
       {/each}
      </tbody></table></div>
     </details>
    {/if}
   </div>
  {/if}

  <div class="retention-history">
   <div class="section-head"><h3>История ротации</h3>{#if data.next_run}<span class="secondary">Следующий плановый запуск: {fmt(data.next_run)}</span>{/if}</div>
   {#if data.runs.length===0}<p class="secondary">Ротация ещё не запускалась.</p>
   {:else}
    <div class="table-scroll"><table><thead><tr><th>Запуск</th><th>Способ</th><th>Состояние</th><th>Удалено</th><th>Результат</th></tr></thead><tbody>
     {#each data.runs as run(run.id)}
      <tr>
       <td>{fmtFull(run.started_at??run.created_at)}{#if run.finished_at}<small class="subline">Завершён {fmt(run.finished_at)}</small>{:else if run.next_attempt_at}<small class="subline">Повтор {fmt(run.next_attempt_at)}</small>{/if}</td>
       <td>{triggerLabel(run.trigger)}{#if run.attempts&&run.attempts>1}<small class="subline">Попыток: {run.attempts}</small>{/if}</td>
       <td><span class={'status '+stateTone(runState(run))}>{stateLabel(runState(run))}</span></td>
       <td>Удалено: {run.deleted_count} из {run.planned_delete}<small class="subline">Не удалено: {run.not_deleted??Math.max(0,run.planned_delete-run.deleted_count)}</small>{#if run.skipped_count||run.failed_count}<small class="subline">Пропущено: {run.skipped_count??0} · ошибок: {run.failed_count??0}</small>{/if}</td>
       <td>
        {#if run.detail}<p class="run-detail-text">{run.detail}</p>{/if}
        {#if run.prune_run_id}
         <div class="linked-prune">
          <small title="Показатели Restic prune — логический объём данных, обработанных prune; не означает освобождённое место на диске">Очистка (prune): <strong>{pruneLabel(run.prune_state)}</strong> · {pruneReportLabel(run.prune_reported_blobs,run.prune_reported_size)}{#if run.prune_attempts&&run.prune_attempts>1} · попыток {run.prune_attempts}{/if}</small>
          <button class="text-button" type="button" onclick={()=>navigatePath('/storages/'+encodeURIComponent(run.repository_id)+'/checks')}>Проверки хранилища</button>
         </div>
        {/if}
        {#if run.notes}<details class="run-notes"><summary>Ожидания, повторы и unlock</summary><pre>{run.notes}</pre></details>{/if}
        {#if run.items.length>0}
         <details><summary>Точные снимки ({run.items.length})</summary>
          <ul class="retention-items">{#each run.items as item(item.snapshot_id)}<li><code>{item.snapshot_id}</code> · {fmt(item.committed_at)} · {itemLabel(item.state)}{#if item.detail} · {item.detail}{/if}</li>{/each}</ul>
         </details>
        {/if}
       </td>
      </tr>
     {/each}
    </tbody></table></div>
   {/if}
  </div>
 {:else if loading}<p class="secondary">Загрузка политики хранения…</p>{/if}
</section>

<style>
 .retention-panel{display:grid;gap:18px}
 .retention-panel h3,.retention-panel h4{margin:0}
 .retention-form{display:grid;grid-template-columns:repeat(auto-fit,minmax(210px,1fr));gap:14px;align-items:end;border:1px solid var(--line);border-radius:10px;padding:16px}
 .retention-form label{display:grid;gap:6px;font-size:13px;font-weight:600}
 .retention-form input[type=number],.retention-form input:not([type]){padding:8px;border:1px solid var(--line);border-radius:7px;background:#fff;color:var(--text)}
 .retention-toggle{display:flex!important;flex-direction:row;align-items:center;gap:9px}
 .retention-toggle input{width:auto}
 .full{grid-column:1/-1}
 .helper{font-size:12px;color:var(--muted);font-weight:400}
 .retention-preview,.retention-history{display:grid;gap:12px;border:1px solid var(--line);border-radius:10px;padding:16px}
 .section-head{display:flex;align-items:center;justify-content:space-between;gap:12px;flex-wrap:wrap}
 .warning-box{border:1px solid #e6c47a;background:#fff8e6;color:#6d4b08;border-radius:9px;padding:11px 13px;font-size:13px}
 .error{border:1px solid #f3b5b5;border-radius:9px;color:#a03939;background:#fff2f2;padding:11px 13px}
 .notice{border:1px solid #cbe9d5;border-radius:9px;background:#effaf3;color:#226d46;padding:11px 13px}
 .keep-details summary{cursor:pointer;font-weight:650;margin:8px 0}
 .reason-list{margin:0;padding-left:16px}
 code{overflow-wrap:anywhere}
 .run-detail-text{white-space:pre-wrap;margin:0 0 5px;overflow-wrap:anywhere}
 .linked-prune{display:grid;gap:3px;margin:6px 0;padding:7px 9px;border:1px solid var(--line);border-radius:7px;background:#f7f9fc}
 .run-notes{margin:5px 0}
 .run-notes pre{white-space:pre-wrap;overflow-wrap:anywhere;background:#f6f8fb;padding:8px;border-radius:6px;margin:4px 0 0;font-size:12px}
 .retention-items{margin:6px 0 0;padding-left:18px;max-height:240px;overflow:auto;font-size:12px}
 .table-scroll{overflow:auto}
 table{width:100%;border-collapse:collapse;font-size:13px}
 th,td{padding:8px;border-bottom:1px solid var(--line);text-align:left;vertical-align:top}
 th{font-size:12px;color:var(--muted)}
 .form-actions{display:flex;gap:9px;flex-wrap:wrap}
 .status{display:inline-flex;white-space:nowrap;border-radius:7px;padding:5px 10px;color:#fff;background:#48576e;font-size:11px;font-weight:750}
 .status.good-state{background:#146541}.status.warn-state{background:#865010}.status.info-state{background:#2252a0}
 .subline{display:block;font-size:12px;color:var(--muted);margin-top:4px}
</style>
