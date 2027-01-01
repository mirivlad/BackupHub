<script lang="ts">
 import {onMount} from 'svelte';
 import {
  phaseLabel,phaseStateLabel,phaseTone,findPhase,activePhase,readPhaseLabel,formatBytes,formatSpeed,formatETA,formatAge,formatTime,phaseDuration,outcomeLabel,progressPercentText,shortPath,isPhaseStale,
  type BackupProgress,type ProgressPhase
 } from './progress';
 let {progress,compact=false}:{progress:BackupProgress;compact?:boolean}=$props();
 let now=$state(Date.now());
 onMount(()=>{const timer=setInterval(()=>{now=Date.now();},1000);return()=>clearInterval(timer);});
 let current=$derived(activePhase(progress));
 let readPhase=$derived(findPhase(progress,'read'));
 let resticPhase=$derived(findPhase(progress,'restic'));
 let verifyPhase=$derived(findPhase(progress,'verify'));
 function hasProgress(phase:ProgressPhase){
  return phase.state==='running'||phase.state==='done'||phase.state==='failed'||phase.state==='interrupted';
 }
 function hasByteTotal(phase:ProgressPhase){return phase.total_bytes!==undefined&&phase.total_bytes!==null&&phase.total_bytes>0;}
 function hasFileTotal(phase:ProgressPhase){return phase.total_files!==undefined&&phase.total_files!==null&&phase.total_files>0;}
 function percentValue(phase:ProgressPhase){
  if(phase.percent!==undefined&&phase.percent!==null&&Number.isFinite(phase.percent))return Math.min(1,Math.max(0,phase.percent));
  if(hasByteTotal(phase))return Math.min(1,Math.max(0,(phase.bytes??0)/(phase.total_bytes!??1)));
  if(hasFileTotal(phase))return Math.min(1,Math.max(0,(phase.files??0)/(phase.total_files!??1)));
  return undefined;
 }
 function effectiveTotal(phase:ProgressPhase){
  if(hasByteTotal(phase))return {value:phase.bytes??0,max:phase.total_bytes!,unit:'bytes' as const};
  if(hasFileTotal(phase))return {value:phase.files??0,max:phase.total_files!,unit:'files' as const};
  return undefined;
 }
 function phaseMetricText(phase:ProgressPhase){
  const parts:string[]=[];
  if(phase.bytes!==undefined&&phase.bytes>0)parts.push(formatBytes(phase.bytes));
  if(phase.files!==undefined&&phase.files>0)parts.push('файлов: '+new Intl.NumberFormat('ru-RU').format(phase.files));
  return parts.join(' · ');
 }
 function phaseTargetText(phase:ProgressPhase){
  if(hasByteTotal(phase))return 'из '+formatBytes(phase.total_bytes);
  if(hasFileTotal(phase))return 'из '+new Intl.NumberFormat('ru-RU').format(phase.total_files!)+' файлов';
  return '';
 }
 function lastProgressText(phase:ProgressPhase){
  if(!phase.last_progress_at)return '';
  if(isPhaseStale(phase,now))return 'Нет прогресса: '+formatAge(phase.last_progress_at,now).replace(' назад','');
  return 'Прогресс: '+formatTime(phase.last_progress_at)+' ('+formatAge(phase.last_progress_at,now)+')';
 }
 function isStale(phase:ProgressPhase){return isPhaseStale(phase,now);}
 function outcomeText(){return outcomeLabel(progress.outcome);}
 const numberFormat=new Intl.NumberFormat('ru-RU');
 function metricSummary(phase:ProgressPhase){
  let main='';
  if(hasByteTotal(phase))main=formatBytes(phase.bytes??0)+' '+phaseTargetText(phase);
  else if(hasFileTotal(phase))main='файлов: '+numberFormat.format(phase.files??0)+' '+phaseTargetText(phase);
  else main=phaseMetricText(phase);
  if(phase.key==='read'&&main)main=readPhaseLabel(progress)+': '+main;
  if(!main&&(phase.key==='read'||phase.key==='restic'||phase.key==='verify')&&phase.state==='running'){
   main=phase.key==='read'?readPhaseLabel(progress)+': объём и ETA не определены':'Объём и ETA не определены';
  }
  const parts=[];
  if(main)parts.push(main);
  const live=phase.state==='running'&&!progress.final&&!isPhaseStale(phase,now);
  if(live&&formatSpeed(phase.speed_bps))parts.push(formatSpeed(phase.speed_bps));
  if(live&&formatETA(phase.eta_seconds))parts.push('осталось ~'+formatETA(phase.eta_seconds));
  return parts.join(' · ');
 }
 function finalLine(){
  const parts:string[]=[];
  if(outcomeText())parts.push(outcomeText());
  const restic=findPhase(progress,'restic');
  if(restic&&hasProgress(restic)&&phaseMetricText(restic))parts.push('Restic: '+phaseMetricText(restic));
  else if(!outcomeText())parts.push('Операция завершена');
  if(progress.new_data_bytes!==undefined)parts.push('в репозиторий: '+formatBytes(progress.new_data_bytes));
  return parts.join(' · ');
 }
 function summaryLine(){
  if(progress.final)return (outcomeText()||'Операция завершена')+' · обновлено '+formatTime(progress.updated_at);
  if(current)return phaseLabel(current.key)+' · '+phaseStateLabel(current.state)+' · обновлено '+formatTime(progress.updated_at);
  return 'Ожидание первого отчёта…';
 }
</script>

<div class="backup-progress" class:compact aria-label={compact?'Ход выполнения задания':'Ход выполнения резервного копирования'}>
 {#if compact}
  <ol class="phase-strip" aria-label="Этапы выполнения">
   {#each progress.phases as phase(phase.key)}
    <li class={'phase-dot '+phaseTone(phase.state)} aria-label={phaseLabel(phase.key)+': '+phaseStateLabel(phase.state)} title={phaseLabel(phase.key)+': '+phaseStateLabel(phase.state)}>
     <span class="dot" aria-hidden="true"></span><span class="dot-label">{phaseLabel(phase.key)}</span>
    </li>
   {/each}
  </ol>
  {#if progress.final}
   <p class="final-line">{finalLine()}</p>
  {:else if current}
   {@const bar=effectiveTotal(current)}
   <div class="current-phase">
    <div class="phase-head"><strong>{phaseLabel(current.key)}</strong><span class={'state-badge '+phaseTone(current.state)}>{phaseStateLabel(current.state)}</span></div>
    {#if current.detail}<p class="phase-detail">{current.detail}</p>{/if}
    {#if bar}
     <div class="progress-line"><progress class="progress-bar" value={bar.value} max={bar.max} aria-label={phaseLabel(current.key)}></progress><span class="percent">{progressPercentText(current)}</span></div>
     <p class="metric-line">{metricSummary(current)}</p>
    {:else if current.state==='running'}
     <progress class="progress-bar" aria-label={phaseLabel(current.key)+': объём неизвестен'}></progress>
     {#if metricSummary(current)}<p class="metric-line">{metricSummary(current)}</p>{/if}
    {/if}
    {#if current.current_path}<p class="progress-path" title={current.current_path}>{shortPath(current.current_path,120)}</p>{/if}
    {#if lastProgressText(current)}<p class:stalled={isStale(current)} class="progress-time">{lastProgressText(current)}</p>{/if}
   </div>
  {:else}
   <p class="final-line">Ожидание первого отчёта о ходе выполнения…</p>
  {/if}
 {:else}
  <p class="progress-summary">{summaryLine()}</p>
  <ol class="phase-timeline" aria-label="Подробности этапов">
   {#each progress.phases as phase(phase.key)}
    {@const bar=effectiveTotal(phase)}
    <li class={'phase-row '+phaseTone(phase.state)}>
     <div class="phase-title"><span class="phase-name">{phaseLabel(phase.key)}</span><span class={'state-badge '+phaseTone(phase.state)}>{phaseStateLabel(phase.state)}</span>{#if phaseDuration(phase)}<span class="phase-duration">{phaseDuration(phase)}</span>{/if}</div>
     {#if phase.detail}<p class="phase-detail">{phase.detail}</p>{/if}
     {#if hasProgress(phase)&&(phase.bytes||phase.files||phase.total_bytes||phase.total_files||phase.speed_bps||phase.current_path)}
      {#if bar}
       <div class="progress-line"><progress class="progress-bar" value={bar.value} max={bar.max} aria-label={phaseLabel(phase.key)}></progress><span class="percent">{progressPercentText(phase)}</span></div>
       <p class="metric-line">{metricSummary(phase)}</p>
      {:else if phase.state==='running'}
       <progress class="progress-bar" aria-label={phaseLabel(phase.key)+': объём неизвестен'}></progress>
       {#if metricSummary(phase)}<p class="metric-line">{metricSummary(phase)}</p>{/if}
      {:else if metricSummary(phase)}
       <p class="metric-line">{metricSummary(phase)}</p>
      {/if}
      {#if phase.current_path}<p class="progress-path" title={phase.current_path}>{compact?shortPath(phase.current_path,120):phase.current_path}</p>{/if}
      {#if lastProgressText(phase)}<p class:stalled={isStale(phase)} class="progress-time">{lastProgressText(phase)}</p>{/if}
     {/if}
    </li>
   {/each}
  </ol>
  {#if progress.final}
   <div class="final-summary">
    <strong>Итоги попытки</strong>
    <ul>
     {#if readPhase&&readPhase.state==='done'&&(readPhase.bytes||readPhase.files)}
      <li>{readPhaseLabel(progress)+': '+phaseMetricText(readPhase)}</li>
     {/if}
     {#if resticPhase&&(resticPhase.bytes||resticPhase.files)}
      <li>{'Обработано Restic (логически): '+phaseMetricText(resticPhase)}</li>
     {/if}
     {#if progress.new_data_bytes!==undefined}
      <li>Добавлено новых данных в репозиторий: {formatBytes(progress.new_data_bytes)}</li>
     {/if}
     {#if progress.new_data_packed_bytes!==undefined}
      <li>Объём новых данных в пакетах (со сжатием): {formatBytes(progress.new_data_packed_bytes)}</li>
     {/if}
     {#if progress.files_new!==undefined||progress.files_changed!==undefined||progress.files_unmodified!==undefined}
      <li>Файлы Restic: новых {progress.files_new??0} · изменённых {progress.files_changed??0} · без изменений {progress.files_unmodified??0}</li>
     {/if}
     {#if verifyPhase&&verifyPhase.state==='done'&&(verifyPhase.files||verifyPhase.bytes)}
      <li>{'Проверено: '+phaseMetricText(verifyPhase)}</li>
     {/if}
    </ul>
   </div>
  {/if}
 {/if}
</div>

<style>
 .backup-progress{display:grid;gap:8px;min-width:0;font-size:12px;color:var(--text)}
 .compact{gap:6px}
 .phase-strip{display:flex;flex-wrap:wrap;gap:4px;list-style:none;margin:0;padding:0}
 .phase-dot{display:inline-flex;align-items:center;gap:4px;border:1px solid var(--line);border-radius:999px;padding:2px 6px;font-size:10px;color:var(--muted);background:#fff;white-space:nowrap}
 .phase-dot .dot{width:6px;height:6px;border-radius:50%;background:#9aa8ba;flex:0 0 auto}
 .phase-dot.good-state .dot{background:#146541}
 .phase-dot.active-state .dot{background:#2252a0;box-shadow:0 0 0 2px #2252a033}
 .phase-dot.error-state .dot{background:#a22230}
 .phase-dot.muted .dot{background:#b7c0cd}
 .phase-dot.active-state{border-color:#b9cff3;color:#2252a0;background:#f3f8ff}
 .phase-dot.error-state{border-color:#efc4c7;color:#a22230;background:#fff7f7}
 .phase-dot.good-state{color:#146541}
 .dot-label{font-weight:650}
 .phase-head{display:flex;align-items:center;gap:8px;flex-wrap:wrap;min-width:0}
 .phase-head strong{font-size:12px;min-width:0;overflow-wrap:anywhere}
 .state-badge{display:inline-flex;align-items:center;border-radius:6px;padding:2px 6px;font-size:10px;font-weight:750;color:#fff;background:#48576e;white-space:nowrap}
 .state-badge.good-state{background:#146541}
 .state-badge.active-state{background:#2252a0}
 .state-badge.warn-state{background:#865010}
 .state-badge.error-state{background:#a22230}
 .state-badge.muted{background:#b7c0cd;color:#334155}
 .state-badge.pending-state{background:#e5eaf2;color:#5b6b80}
 .progress-line{display:flex;align-items:center;gap:8px;min-width:0}
 .progress-bar{width:100%;height:9px;min-width:0;accent-color:var(--primary)}
 .percent{font-variant-numeric:tabular-nums;font-weight:700;color:var(--primary);white-space:nowrap}
 .metric-line{margin:0;font-size:11px;color:var(--muted);overflow-wrap:anywhere;font-variant-numeric:tabular-nums}
 .phase-detail{margin:0;font-size:11px;color:var(--muted);overflow-wrap:anywhere}
 .progress-path{margin:0;font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:11px;color:var(--text);overflow-wrap:anywhere;min-width:0}
 .compact .progress-path{white-space:nowrap;overflow:hidden;text-overflow:ellipsis;overflow-wrap:normal}
 .progress-time{margin:0;font-size:10px;color:var(--muted)}
 .progress-time.stalled{color:#865010;font-weight:700}
 .final-line{margin:0;font-size:11px;color:var(--muted);overflow-wrap:anywhere}
 .progress-summary{margin:0;font-weight:650;overflow-wrap:anywhere}
 .phase-timeline{display:grid;gap:7px;list-style:none;margin:0;padding:0}
 .phase-row{border:1px solid var(--line);border-radius:7px;padding:7px 9px;display:grid;gap:4px;min-width:0;background:#fbfcfe}
 .phase-row.active-state{border-color:#b9cff3;background:#f5f9ff}
 .phase-row.error-state{border-color:#efc4c7;background:#fff7f7}
 .phase-row.muted{background:#f8fafc}
 .phase-title{display:flex;align-items:center;gap:7px;flex-wrap:wrap;min-width:0}
 .phase-name{font-weight:700;overflow-wrap:anywhere}
 .phase-duration{margin-left:auto;font-size:10px;color:var(--muted);white-space:nowrap}
 .final-summary{border-top:1px solid var(--line);padding-top:7px;display:grid;gap:4px}
 .final-summary ul{margin:0;padding-left:18px;display:grid;gap:2px;color:var(--muted)}
</style>
