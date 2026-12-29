<script lang="ts">
 import {onMount} from 'svelte';
 import VerificationHistory from './VerificationHistory.svelte';
 import {checkActive, checkDate, type CheckMode, type CheckSchedule, type VerificationRun} from './verification';

 type PruneRun={id:string;repository_id:string;trigger:string;origin?:string;retention_run_id?:string;state:string;created_at:string;started_at?:string;finished_at?:string;next_attempt_at?:string;attempts?:number;retry_pending?:boolean;reported_blobs:number|null;reported_size:string|null;detail:string;notes?:string};
 type Checks = {schedule: CheckSchedule; runs: VerificationRun[]; prunes?: PruneRun[]};
 let {id, name, canConfigure, canRun, request, refreshStorages}:{
  id: string;
  name: string;
  canConfigure: boolean;
  canRun: boolean;
  request: <T>(path: string, options?: RequestInit) => Promise<T>;
  refreshStorages: () => Promise<void>;
 } = $props();
 let data = $state<Checks>();
 let mode = $state<CheckMode>('metadata');
 let scheduleMode = $state<CheckMode>('metadata');
 let hours = $state<number | undefined>(0);
 let busy = $state(false);
 let loading = $state(false);
 let error = $state('');
 let notice = $state('');
 const controller = new AbortController();
 const path = $derived('/storages/'+encodeURIComponent(id));
 const active = $derived(data?.runs.some(run => checkActive(run.state)) ?? false);
 const csrf = () => decodeURIComponent(document.cookie.split('; ').find(c => c.startsWith('backuphub_csrf='))?.slice('backuphub_csrf='.length) ?? '');

 async function refresh(){
  if (loading) return;
  loading = true;
  try {
   const next = await request<Checks>(path+'/checks', {signal: controller.signal});
   if (!data) {
    scheduleMode = next.schedule.mode;
    hours = next.schedule.interval_hours;
   }
   data = next;
  } catch (e) {
   if (!controller.signal.aborted) error = e instanceof Error ? e.message : 'История проверок недоступна';
  } finally {
   loading = false;
  }
 }

 async function submit(operation: 'checks' | 'check-schedule'){
  busy = true;
  error = '';
  notice = '';
  try {
   const schedule = operation === 'check-schedule';
   await request(path+'/'+operation, {
    method: schedule ? 'PUT' : 'POST',
    headers: {'Content-Type':'application/json','X-BackupHub-CSRF':csrf()},
    body: JSON.stringify(schedule ? {mode:scheduleMode,interval_hours:hours} : {mode}),
    signal: controller.signal
   });
   notice = schedule ? 'Расписание сохранено.' : 'Проверка поставлена в очередь.';
   await Promise.all([refresh(), refreshStorages()]);
  } catch (e) {
   if (!controller.signal.aborted) error = e instanceof Error ? e.message : 'Операция не выполнена';
  } finally {
   busy = false;
  }
 }
 async function queuePrune(){
  if(!window.confirm('Запустить Restic prune этого хранилища? Он освобождает неиспользуемые данные и требует эксклюзивной блокировки репозитория. Живые снимки не удаляются.'))return;
  busy=true;error='';notice='';
  try{
   await request(path+'/prune',{method:'POST',headers:{'X-BackupHub-CSRF':csrf()},signal:controller.signal});
   notice='Prune поставлен в очередь. Он выполнится при отсутствии активных копирований.';
   await Promise.all([refresh(),refreshStorages()]);
  }catch(e){if(!controller.signal.aborted)error=e instanceof Error?e.message:'Prune не запущен';}
  finally{busy=false;}
 }
 function pruneLabel(state:string,retry?:boolean){if(state==='failed'&&retry)return 'Ошибка · ожидает повтора';return ({queued:'В очереди',running:'Выполняется',passed:'Завершено',failed:'Ошибка',interrupted:'Прервано'} as Record<string,string>)[state]??state;}
 function pruneTone(state:string){return state==='passed'?'good-state':state==='queued'||state==='running'?'info-state':'warn-state';}
 function pruneDate(value:string){return new Date(value).toLocaleString('ru-RU',{dateStyle:'short',timeStyle:'short'});}
 function pruneReportLabel(blobs:number|null|undefined,size:string|null|undefined){if(blobs===null||blobs===undefined||!size)return 'Restic prune: объём обработанных данных неизвестен';return 'Restic prune: обработано '+new Intl.NumberFormat('ru-RU').format(blobs)+' блобов / '+size+' (логический объём, не гарантирует освобождение места на диске)';}
 function pruneOrigin(run:PruneRun){if(run.origin==='retention')return 'Автоматически после ротации';if(run.origin==='upgrade')return 'Автоматически после обновления с 0.8.0';return 'Вручную';}

 onMount(() => {
  void refresh();
  const poll = setInterval(() => {
   if (!busy) void refresh();
  }, 4000);
  return () => {clearInterval(poll); controller.abort();};
 });
</script>

<div class="verification-panel">
 <h3>Проверки · {name}</h3>
 {#if canRun}
  <form onsubmit={event => {event.preventDefault(); void submit('checks');}}>
   <label>Режим ручной проверки
    <select bind:value={mode}>
     <option value="metadata">Метаданные</option>
     <option value="data">Все данные</option>
    </select>
   </label>
   <button type="submit" disabled={!data || busy || active}>Проверить хранилище</button>
  </form>
 {/if}
 {#if canConfigure && data}
  <form onsubmit={event => {event.preventDefault(); void submit('check-schedule');}}>
   <label>Режим по расписанию
    <select bind:value={scheduleMode}>
     <option value="metadata">Метаданные</option>
     <option value="data">Все данные</option>
    </select>
   </label>
   <label>Интервал в часах (0 — выключено)
    <input type="number" min="0" max="8760" step="1" required bind:value={hours}/>
   </label>
   <button class="outline" type="submit" disabled={busy}>Сохранить расписание</button>
  </form>
 {/if}
 {#if data?.schedule.next_run}
  <p class="secondary">Следующий запуск {checkDate(data.schedule.next_run)}</p>
 {:else if data}
  <p class="secondary">Плановые проверки выключены.</p>
 {/if}
 {#if error}<p class="error" role="alert">{error}</p>{/if}
 {#if notice}<p class="notice" role="status">{notice}</p>{/if}
 {#if data}<VerificationHistory runs={data.runs}/>{:else if loading}<p class="secondary">Загрузка проверок…</p>{/if}
 <div class="prune-panel">
  <h3>Освобождение места · prune</h3>
  <p class="secondary">Restic prune удаляет неиспользуемые данные репозитория. BackupHub автоматически ставит его после ротации, которая удалила снимки; отдельный ручной запуск ниже нужен для обслуживания вне ротации и требует эксклюзивной блокировки. Живые снимки не удаляются; перед запуском убедитесь, что свободного места достаточно для временных файлов Restic.</p>
  {#if canConfigure}<div class="heading-actions"><button class="outline" type="button" disabled={!data||busy||!!data.prunes?.some(run=>run.state==='queued'||run.state==='running')} onclick={()=>void queuePrune()}>Запустить prune</button></div>{/if}
  {#if data?.prunes?.length}
   <ul class="prune-runs">
    {#each data.prunes as run(run.id)}
     <li>
      <div class="prune-run"><strong>{pruneDate(run.started_at??run.created_at)}</strong><span class={'check-badge '+pruneTone(run.state)}>{pruneLabel(run.state,run.retry_pending)}</span><small>{pruneOrigin(run)}{#if run.attempts&&run.attempts>1} · попыток {run.attempts}{/if} · <span title="Показатели Restic prune — логический объём данных, обработанных prune; не означает освобождённое место на диске">{pruneReportLabel(run.reported_blobs,run.reported_size)}</span></small></div>
      {#if run.next_attempt_at}<small class="subline">Следующий повтор: {pruneDate(run.next_attempt_at)}</small>{/if}
      {#if run.detail}<details open={run.state==='failed'}><summary>Подробности</summary><pre>{run.detail}</pre></details>{/if}
      {#if run.notes}<details><summary>Ожидания, повторы и unlock</summary><pre>{run.notes}</pre></details>{/if}
     </li>
    {/each}
   </ul>
  {:else if data}<p class="secondary">Prune ещё не запускался.</p>{/if}
 </div>
</div>

<style>
 .verification-panel{border:1px solid var(--line);border-radius:9px;padding:14px;margin-bottom:20px}
 .verification-panel h3{margin-top:0}
 form{display:flex;align-items:end;gap:10px;flex-wrap:wrap;margin:0 0 12px}
 label{display:grid;gap:6px}
 input,select{padding:8px;border:1px solid var(--line);border-radius:7px;background:#fff;color:var(--text)}
 button{min-height:36px}
 .prune-panel{border-top:1px solid var(--line);margin-top:16px;padding-top:14px}
 .prune-panel h3{margin:0 0 8px}
 .prune-runs{margin:10px 0 0;padding:0;list-style:none;max-height:280px;overflow:auto}
 .prune-runs li{border-top:1px solid var(--line);padding:9px 0}
 .prune-run{display:flex;align-items:center;gap:10px;flex-wrap:wrap}
 .prune-run strong{font-size:12px}
</style>
