<script lang="ts">
 import {onMount} from 'svelte';
 import type {Route,Navigate} from './navigation';
 import StorageVerification from './StorageVerification.svelte';
 import {checkDate,checkLabel,checkTone,type CheckStatus} from './verification';
 type Storage={id:string;name:string;path:string;free_bytes:number;status:string;password_mode:'password'|'no_password';metadata_check:CheckStatus;data_check:CheckStatus};
 type Mount={path:string;filesystem:string;free_bytes:number};
 type Entry={name:string;path:string};
 let {onCreated,canConfigure,canRun,route,navigatePath,backTo,registerGuard}:{onCreated:()=>Promise<void>;canConfigure:boolean;canRun:boolean;route:Route;navigatePath:Navigate;backTo:(fallback?:string,force?:boolean)=>void;registerGuard:(guard:()=>boolean,dirty:()=>boolean)=>()=>void}=$props();
 let checkID=$derived(route.storageCheck??'');
 let storages=$state<Storage[]>([]);
 const checkStorage=$derived(storages.find(storage=>storage.id===checkID));
 let mounts=$state<Mount[]>([]);
 let entries=$state<Entry[]>([]);
 let chosen=$state('');
 let selectedMount=$state('');
 let storageName=$state('');
 let folder=$state('BackupHub');
 let useExisting=$state(false);
 let passwordMode=$state<'password'|'no_password'>('password');
 let busy=$state(false);
 let error=$state('');
 let notice=$state('');
 let creating=$state(false);
 function dirty(){return route.editor==='new'&&!!(chosen||storageName||folder!=='BackupHub'||useExisting);}
 function canLeave(){return !creating&&(!dirty()||window.confirm('Есть несохранённые изменения. Покинуть страницу без сохранения?'));}
 $effect(()=>{const path=route.path;void path;chosen='';selectedMount='';entries=[];storageName='';folder='BackupHub';useExisting=false;});

 const gb=(bytes:number)=>new Intl.NumberFormat('ru-RU',{maximumFractionDigits:1}).format(bytes/1073741824)+' ГиБ';
 function csrf(){return decodeURIComponent(document.cookie.split('; ').find(c=>c.startsWith('backuphub_csrf='))?.slice('backuphub_csrf='.length)??'');}
 async function request<T>(path:string,opts:RequestInit={}):Promise<T>{
  const response=await fetch('/api/v1/backup'+path,{...opts,credentials:'same-origin'});
  const data:unknown=await response.json().catch(()=>null);
  if(!response.ok)throw new Error(data&&typeof data==='object'&&'error' in data?String((data as {error:unknown}).error):'HTTP '+response.status);
  return data as T;
 }
 let refreshing=false;
 async function refreshStorages(){
  if(refreshing)return;
  refreshing=true;
  try{
   storages=(await request<{storages:Storage[]}>('/storages')).storages;
  }finally{refreshing=false;}
 }
 async function load(){
  busy=true;error='';
  try{
   const tasks=[refreshStorages()];
   if(canConfigure){
    tasks.push(request<{mounts:Mount[]}>('/storages/mounts').then(data=>{mounts=data.mounts;}));
    tasks.push(fetch('/api/v1/system/settings',{credentials:'same-origin'}).then(async response=>{
     const data=await response.json();
     if(!response.ok)throw new Error(data.error??'Настройки недоступны');
     passwordMode=data.default_repository_password_mode;
    }));
   }
   await Promise.all(tasks);
  }catch(e){error=e instanceof Error?e.message:'Список дисков недоступен';}
  finally{busy=false;}
 }
 async function browse(p:string){
  busy=true;error='';
  try{
   const data=await request<{entries:Entry[]}>('/storages/browse?path='+encodeURIComponent(p));
   chosen=p;entries=data.entries;
   if(mounts.some(x=>x.path===p))selectedMount=p;
  }catch(e){error=e instanceof Error?e.message:'Невозможно открыть папку';}
  finally{busy=false;}
 }
 async function create(){
  creating=true;busy=true;error='';notice='';
  try{
   const created=await request<Storage>('/storages',{method:'POST',headers:{'Content-Type':'application/json','X-BackupHub-CSRF':csrf()},body:JSON.stringify({name:storageName,parent_path:chosen,folder:useExisting?'':folder,password_mode:passwordMode})});
   notice='Хранилище «'+created.name+'» подключено: '+created.path;
   storageName='';folder='BackupHub';useExisting=false;
   await load();await onCreated();creating=false;backTo('/storages',true);
  }catch(e){error=e instanceof Error?e.message:'Не удалось создать хранилище';}
  finally{busy=false;creating=false;}
 }
 function back(){
  const m=mounts.find(x=>x.path===selectedMount)??mounts.filter(x=>chosen===x.path||chosen.startsWith(x.path+'/')).sort((a,b)=>b.path.length-a.path.length)[0];
  if(!m)return;
  if(chosen===m.path)return;
  const p=chosen.slice(0,chosen.lastIndexOf('/'));
  void browse(p.startsWith(m.path)?p:m.path);
 }
 onMount(()=>{
  const unregister=registerGuard(canLeave,dirty);
  void load();
  const poll=setInterval(()=>{if(!busy)void refreshStorages().catch(()=>{});},5000);
  return ()=>{clearInterval(poll);unregister();};
 });
</script>
<section class="detail-card">
 <div class="storage-heading"><div><h2>{route.editor?'Новое хранилище':route.storageCheck?'Проверки хранилища':'Подключённые хранилища'}</h2><p class="secondary">{route.editor?'Выберите точку монтирования и каталог.':route.storageCheck?'История и расписания проверки целостности.':'Подключённые тома и доступное место для резервных копий.'}</p></div><div class="storage-heading-actions"><button class="outline" onclick={()=>void load()} disabled={busy}>Обновить диски</button>{#if canConfigure&&!route.editor&&!route.storageCheck}<button class="primary" onclick={()=>navigatePath('/storages/new')}>＋ Хранилище</button>{/if}</div></div>
 {#if error}<p class="error" role="alert">{error}</p>{/if}
 {#if notice}<p class="notice" role="status">{notice}</p>{/if}
 {#if !route.editor&&!route.storageCheck}
 <div class="storage-grid">
  {#each storages as s (s.id)}
   <div class="storage-item">
    <strong>{s.name}</strong><code>{s.path}</code>
    <small>{s.status==='available'?'Доступно · свободно '+gb(s.free_bytes):'Недоступно'}</small>
    <small>{s.password_mode==='no_password'?'Без пароля':'С паролем (нужен ключ)'}</small>
    {#each [{label:'Метаданные',check:s.metadata_check},{label:'Все данные',check:s.data_check}] as {label,check}}
     <div class="storage-status">
      <small>{label}</small>
      <span class={'check-badge '+checkTone(check.state)} title={check.finished_at ? checkDate(check.finished_at) : ''}>{checkLabel(check.state)}</span>
     </div>
    {/each}
    <button class="outline" onclick={()=>navigatePath('/storages/'+s.id+'/checks')}>Проверки хранилища</button>
   </div>
  {/each}
 </div>
 {:else if route.storageCheck}
 {#if checkStorage}
  {#key checkStorage.id}
   <StorageVerification id={checkStorage.id} name={checkStorage.name} {canConfigure} {canRun} {request} {refreshStorages}/>
  {/key}
 {:else if !busy}<p class="secondary">Хранилище не найдено или недоступно.</p>
 {/if}
 {:else if route.editor&&canConfigure}
 <h3>Выбор расположения</h3>
 <p class="secondary">Выберите диск и каталог для сохранения резервных копий.</p>
 {#if mounts.length===0}
  <p class="secondary">Подходящих смонтированных томов нет. Подключи диск или сетевое хранилище в /mnt, /media, /backup, /backup2 либо /srv/backups.</p>
 {:else}
  <div class="mount-list">
   {#each mounts as m (m.path)}
    <button class="outline" class:active={selectedMount===m.path} disabled={busy} onclick={()=>void browse(m.path)}>{m.path} · {m.filesystem} · {gb(m.free_bytes)} свободно</button>
   {/each}
  </div>
  {#if chosen}
   <div class="storage-browser">
    <div class="storage-heading"><strong>Выбранная папка: <code>{chosen}</code></strong><button class="text-button" disabled={busy||chosen===selectedMount} onclick={back}>На уровень выше</button></div>
    <div class="storage-folders">
     {#each entries as entry (entry.path)}
      <button class="outline" disabled={busy} onclick={()=>void browse(entry.path)}>{entry.name}</button>
     {/each}
     {#if entries.length===0}<p class="secondary">Нет вложенных каталогов.</p>{/if}
    </div>
    <form class="storage-form" onsubmit={(event)=>{event.preventDefault();void create();}}>
     <label>Название хранилища<input required maxlength="120" bind:value={storageName} placeholder="Архив на диске 1"/></label>
     <label>Защита архива<select bind:value={passwordMode} disabled={busy}>
      <option value="password">С паролем</option>
      <option value="no_password">Без пароля</option>
     </select></label>
     {#if passwordMode==='password'}<p class="secondary storage-info">Сохраните комплект аварийного восстановления с ключом.</p>{:else}<p class="secondary storage-info">Без пароля: любой, у кого есть доступ к диску, сможет читать этот архив через Restic. В дальнейшем режим репозитория не меняется.</p>{/if}
     <label class="storage-checkbox"><input type="checkbox" bind:checked={useExisting}/> Использовать выбранную папку без создания новой (только если она уже принадлежит backuphub и имеет права 0700)</label>
     {#if !useExisting}
      <label>Новая папка<input required minlength="1" maxlength="64" bind:value={folder}/></label>
     {/if}
     <button class="primary" type="submit" disabled={busy||!chosen}>{useExisting?'Подключить выбранную папку':'Создать папку и подключить хранилище'}</button>
    </form>
   </div>
  {/if}
 {/if}
 {/if}
</section>
<style>
 .storage-heading{display:flex;justify-content:space-between;align-items:center;gap:14px;flex-wrap:wrap;margin-bottom:12px}
 .storage-heading-actions{display:flex;flex-wrap:wrap;gap:8px}
 .storage-heading h2{margin:0 0 6px}.storage-grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(240px,1fr));gap:12px;margin-bottom:20px}
 .storage-item{display:grid;gap:7px;padding:13px;border:1px solid var(--line);border-radius:9px}.storage-item code{overflow-wrap:anywhere}.storage-item small{opacity:.75}
 .storage-status{display:flex;align-items:center;justify-content:space-between;gap:8px}
 .mount-list{display:flex;gap:9px;flex-wrap:wrap}.mount-list button{white-space:normal;text-align:left}
 .storage-browser{margin-top:14px;border:1px solid var(--line);border-radius:9px;padding:14px}.storage-folders{display:flex;gap:8px;flex-wrap:wrap;max-height:210px;overflow:auto;margin-bottom:14px}
 .storage-form{display:grid;grid-template-columns:repeat(auto-fit,minmax(220px,1fr));gap:12px;align-items:end}
 .storage-form button{white-space:normal;min-width:0}.storage-form label{display:grid;gap:6px}.storage-info{grid-column:1/-1}.storage-checkbox{grid-column:1/-1;display:flex!important;flex-direction:row;align-items:center}.storage-checkbox input{width:auto!important}.storage-form input,.storage-form select{background:#fff;color:var(--text);border:1px solid var(--line);border-radius:7px;padding:10px;min-width:0;width:100%}
</style>
