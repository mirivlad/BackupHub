<script lang="ts">
 import {onMount,tick} from 'svelte';
 import NavIcon from './NavIcon.svelte';
 type Event={id:number;at:string;actor:string;action:string;resource:string;details?:{version?:number;actor_name?:string;actor_role?:string;object_kind?:string;object_name?:string;result?:string;status_code?:string;attempted_login?:string;peer_ip?:string}};
 const actionNames:Record<string,string>={
 'admin.created':'Создан администратор','auth.login':'Вход в систему','auth.login_failed':'Неудачный вход','auth.logout':'Выход из системы',
 'source.created':'Создан источник','source.updated':'Изменён источник','source.access_checked':'Проверено подключение',
 'job.created':'Создано задание','job.updated':'Изменено задание','job.storage_changed':'Изменено хранилище задания','job.pause':'Задание приостановлено','job.resume':'Задание включено',
 'backup.queued':'Запрошен запуск','backup.retry':'Запрошен повтор','backup.cancel-retry':'Повтор отменён',
 'storage.created':'Подключено хранилище','storage.check_queued':'Запрошена проверка хранилища','storage.check_schedule_updated':'Изменено расписание проверки',
 'snapshot.restore_check_queued':'Запрошено пробное восстановление','snapshot.export_requested':'Запрошено скачивание','snapshot.restore_to_new':'Файлы восстановлены в новый каталог',
 'system.default_storage_mode_changed':'Изменён режим защиты новых хранилищ'};
 const kinds:Record<string,string>={source:'Источник',job:'Задание',storage:'Хранилище',snapshot:'Снимок',operation:'Операция задания',user:'Пользователь',session:'Веб-интерфейс',settings:'Настройки',unknown:'Неизвестный объект'};
 const roles:Record<string,string>={administrator:'Администратор',backup_operator:'Оператор копирования',restore_operator:'Оператор восстановления',auditor:'Аудитор',viewer:'Наблюдатель'};
 const outcomes:Record<string,string>={success:'Успех',failed:'Ошибка',queued:'В очереди',requested:'Запрошено',unknown:'Неизвестно'};
 const statusNames:Record<string,string>={ok:'Доступен',denied:'Нет прав',missing:'Не найден',auth_failed:'Ошибка входа',timeout:'Тайм-аут',network:'Нет связи',host_key:'Изменился ключ SSH',unsupported:'Не поддерживается',invalid:'Неверные параметры',error:'Ошибка',password:'С паролем',no_password:'Без пароля'};
 let events=$state<Event[]>([]);
 let busy=$state(false);let error=$state('');let hasMore=$state(false);
 let actorFilter=$state('');let actionFilter=$state('');let objectFilter=$state('');let resultFilter=$state('');let dateFrom=$state('');let dateTo=$state('');
 let selected=$state<Event|null>(null);let dialog:HTMLDialogElement;
 const controller=new AbortController();
 const limit=100;
 const actorName=(e:Event)=>e.details?.actor_name|| (e.details?.attempted_login?e.details.attempted_login+' (не подтверждён)':'Неизвестный пользователь');
 const actionName=(e:Event)=>actionNames[e.action]??'Неизвестное действие';
 const objectName=(e:Event)=>{if(e.details?.object_name)return e.details.object_name;const kind=e.details?.object_kind??'unknown';const title=kinds[kind]??'Неизвестный объект';return ['source','job','storage','snapshot','operation','user'].includes(kind)?title+' (имя неизвестно)':title;};
 const result=(e:Event)=>e.details?.result??'unknown';
 const format=(at:string)=>{const d=new Date(at);return Number.isNaN(d.getTime())?at:d.toLocaleString('ru-RU');};
 function dateKey(at:string){const d=new Date(at);return Number.isNaN(d.getTime())?'':[d.getFullYear(),String(d.getMonth()+1).padStart(2,'0'),String(d.getDate()).padStart(2,'0')].join('-');}
 let visible=$derived(events.filter(e=>(!actorFilter||(actorName(e)+' '+e.actor).toLocaleLowerCase().includes(actorFilter.trim().toLocaleLowerCase()))&&(!actionFilter||e.action===actionFilter)&&(!objectFilter||(objectName(e)+' '+e.resource).toLocaleLowerCase().includes(objectFilter.trim().toLocaleLowerCase()))&&(!resultFilter||result(e)===resultFilter)&&(!dateFrom||dateKey(e.at)>=dateFrom)&&(!dateTo||dateKey(e.at)<=dateTo)));
 let actions=$derived([...new Set(events.map(e=>e.action))].sort((a,b)=>(actionNames[a]??a).localeCompare(actionNames[b]??b,'ru')));
 async function load(append=false){
  if(busy)return;busy=true;error='';
  try{
   const before=append&&events.length?'&before_id='+events[events.length-1].id:'';
   const response=await fetch('/api/v1/audit?limit='+limit+before,{credentials:'same-origin',signal:controller.signal});
   const data=await response.json();if(!response.ok)throw new Error(data.error||'Аудит недоступен');
   events=append?[...events,...data.events]:data.events;hasMore=data.events.length===limit;
  }catch(e){if(!controller.signal.aborted)error=e instanceof Error?e.message:'Аудит недоступен';}
  finally{busy=false;}
 }
 async function show(e:Event){selected=e;await tick();dialog.showModal();}
 function reset(){actorFilter='';actionFilter='';objectFilter='';resultFilter='';dateFrom='';dateTo='';}
 onMount(()=>{void load();return()=>controller.abort();});
</script>
<header class="workspace-header"><h1>События безопасности</h1><button class="outline" onclick={()=>void load()} disabled={busy}>Обновить</button></header>
<section class="detail-card">
 {#if error}<p class="error" role="alert">{error}</p>{/if}
 <div class="audit-filters">
  <label>Пользователь<input type="search" bind:value={actorFilter} placeholder="Имя или ID"/></label>
  <label>Событие<select bind:value={actionFilter}><option value="">Все события</option>{#each actions as a}<option value={a}>{actionNames[a]??a}</option>{/each}</select></label>
  <label>Объект<input type="search" bind:value={objectFilter} placeholder="Название или ID"/></label>
  <label>Результат<select bind:value={resultFilter}><option value="">Все результаты</option>{#each Object.entries(outcomes) as [key,label]}<option value={key}>{label}</option>{/each}</select></label>
  <label>С даты<input type="date" bind:value={dateFrom}/></label>
  <label>По дату<input type="date" bind:value={dateTo}/></label>
  <button class="outline" onclick={reset}>Сбросить</button>
 </div>
 <p class="secondary">Показано {visible.length} из {events.length} загруженных событий. Фильтры применяются к загруженной истории.</p>
 {#if !events.length&&!busy}<p class="secondary">Нет событий.</p>{:else if !visible.length&&!busy}<p class="secondary">Нет событий по выбранным условиям.</p>{:else}
 <div class="table-scroll"><table class="audit-table"><thead><tr><th>Время</th><th>Кто</th><th>Действие</th><th>Объект</th><th>Результат</th><th></th></tr></thead><tbody>
 {#each visible as e(e.id)}<tr><td>{format(e.at)}</td><td><strong>{actorName(e)}</strong>{#if e.details?.actor_role}<small>{roles[e.details.actor_role]??e.details.actor_role}{e.details.version===1?'':' (текущая роль)'}</small>{/if}</td><td>{actionName(e)}</td><td>{objectName(e)}{#if e.details?.object_name}<small>{kinds[e.details.object_kind??'unknown']??'Объект'}</small>{/if}</td><td><span class={'check-badge '+(result(e)==='success'?'good-state':result(e)==='failed'?'bad-state':result(e)==='queued'||result(e)==='requested'?'info-state':'')}>{outcomes[result(e)]??'Неизвестно'}</span></td><td><button class="outline info-button" aria-label="Подробности события" title="Подробности события" onclick={()=>void show(e)}><NavIcon name="info" size={17}/></button></td></tr>{/each}
 </tbody></table></div>{/if}
 {#if hasMore}<button class="outline older" onclick={()=>void load(true)} disabled={busy}>{busy?'Загрузка…':'Загрузить более ранние события'}</button>{:else if busy}<p class="secondary">Загрузка…</p>{/if}
</section>
<dialog bind:this={dialog} aria-labelledby="audit-title" onclose={()=>selected=null}>
 {#if selected}<h2 id="audit-title">Подробности события</h2><dl>
 <dt>Время</dt><dd>{format(selected.at)}</dd><dt>Пользователь</dt><dd>{actorName(selected)}</dd>
 <dt>Роль</dt><dd>{roles[selected.details?.actor_role??'']??'Неизвестна'}</dd>
 <dt>Действие</dt><dd>{actionName(selected)}</dd><dt>Объект</dt><dd>{objectName(selected)}</dd><dt>Результат</dt><dd>{outcomes[result(selected)]??'Неизвестно'}</dd>
 {#if selected.details?.status_code}<dt>Детали</dt><dd>{statusNames[selected.details.status_code]??selected.details.status_code}</dd>{/if}
 {#if selected.details?.peer_ip}<dt>IP соединения</dt><dd>{selected.details.peer_ip}</dd>{/if}
 <dt>Код действия</dt><dd><code>{selected.action}</code></dd><dt>ID события</dt><dd>{selected.id}</dd><dt>ID пользователя</dt><dd><code>{selected.actor||'—'}</code></dd><dt>ID объекта / значение</dt><dd><code>{selected.resource||'—'}</code></dd>
 </dl>{#if selected.details?.version!==1}<p class="secondary">Старая запись: имена и роль разрешены по текущему каталогу; первоначальные значения не сохранены.</p>{/if}
 <button class="primary" onclick={()=>dialog.close()}>Закрыть</button>{/if}
</dialog>
<style>
 .audit-filters{display:flex;flex-wrap:wrap;align-items:end;gap:12px}
 .audit-filters label{display:grid;gap:5px;font-size:12px;min-width:120px;flex:1}
 .audit-table td{white-space:normal;overflow-wrap:anywhere;vertical-align:middle}
 .audit-table small{display:block;color:var(--muted);font-size:11px;margin-top:3px}
 .bad-state{background:#a51d31}
 .info-button{display:inline-flex;align-items:center;justify-content:center;min-height:32px;padding:5px 8px}
 .older{margin-top:16px}
 dialog{width:min(640px,calc(100vw - 32px));max-height:85vh;border:1px solid var(--line);border-radius:14px;padding:24px;color:var(--text);background:#fff}
 dialog::backdrop{background:#12203988}
 dl{display:grid;grid-template-columns:minmax(90px,130px) minmax(0,1fr);gap:10px;font-size:13px}
 dt{color:var(--muted)}dd{margin:0;overflow-wrap:anywhere}
</style>
