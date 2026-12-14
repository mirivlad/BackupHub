<script lang="ts">
  import { onMount, tick } from 'svelte';
  import {parseRoute,parentPath,routeAllowed,viewState,listState,workloadState,type Section,type NavigateOptions} from './navigation';
  import BackupPane from './BackupPane.svelte';
  import NavIcon from './NavIcon.svelte';
  import ServiceJournal from './ServiceJournal.svelte';
  import SettingsPane from './SettingsPane.svelte';
  import Workload from './Workload.svelte';

  type User = { id: string; username: string; role: string };
  type SetupStatus = { setup_required: boolean };
  type Health = { service: string; version: string; build_commit?:string; backups_available: boolean; timestamp: string };
  type Identity = { instance_uuid: string; schema_version: number; production_ready: boolean };
  type AuditEvent = { id: number; at: string; actor: string; action: string; resource: string };
  type AuditList = { events: AuditEvent[] };
  type View = 'loading' | 'bootstrap' | 'login' | 'dashboard' | 'error';

  let view = $state<View>('loading');
  let route=$state(parseRoute(location.hash));
  let activeTab=$derived(route.section);
  let returnTo=$state<string|undefined>(history.state?.bhReturn);
  let routeIndex=history.state?.bhIndex??0;
  let guard:()=>boolean=()=>true;
  let dirtyCheck:()=>boolean=()=>false;
  let restoring=false;
  let skipHistoryGuard=false;
  let pageTitle=$state('');
  function registerGuard(check:()=>boolean,dirty:()=>boolean){guard=check;dirtyCheck=dirty;return ()=>{if(guard===check){guard=()=>true;dirtyCheck=()=>false;}};}
  function commitRoute(path:string,options:NavigateOptions={}){
   const next=parseRoute(path);
   if(next.path===route.path&&!options.replace)return;
   if(!options.force&&!guard())return;
   const previous=route.path;
   const index=options.replace?routeIndex:routeIndex+1;
   const back=options.returnTo??(options.replace?returnTo:previous);
   history[options.replace?'replaceState':'pushState']({bhIndex:index,bhReturn:back,bhPrevious:options.replace?history.state?.bhPrevious:previous},'', '#'+next.path);
   routeIndex=index;returnTo=back;route=next;pageTitle='';
   void tick().then(()=>{window.scrollTo(0,0);document.querySelector<HTMLElement>('main.dashboard')?.focus({preventScroll:true});});
  }
  function navigate(tab:Section){commitRoute('/'+tab);}
  function backTo(fallback?:string,force=false){
   const target=returnTo&&returnTo!==route.path&&routeAllowed(parseRoute(returnTo),user?.role??'')?returnTo:(fallback??parentPath(route));
   if(!force&&!guard())return;
   if(routeIndex>0&&history.state?.bhPrevious===target){skipHistoryGuard=true;history.back();return;}
   commitRoute(target,{replace:true,force:true,returnTo:parentPath(parseRoute(target))});
  }
  function editScheduledJob(id:string){commitRoute('/jobs/'+id+'/edit');}
  function onHistory(){
   const next=parseRoute(location.hash);
   if(restoring){if(next.path===route.path)restoring=false;return;}
   if(next.path===route.path)return;
   const idx=history.state?.bhIndex;
   const skip=skipHistoryGuard;skipHistoryGuard=false;
   if(!skip&&!guard()){
    if(typeof idx==='number'&&idx!==routeIndex){restoring=true;history.go(routeIndex-idx);}
    else history.pushState({bhIndex:routeIndex,bhReturn:returnTo},'', '#'+route.path);
    return;
   }
   routeIndex=typeof idx==='number'?idx:routeIndex+1;
   returnTo=history.state?.bhReturn;route=next;pageTitle='';
   void tick().then(()=>window.scrollTo(0,0));
  }
  function beforeUnload(e:BeforeUnloadEvent){if(dirtyCheck()){e.preventDefault();e.returnValue='';}}
  function link(e:MouseEvent,path:string){if(e.button===0&&!e.metaKey&&!e.ctrlKey&&!e.shiftKey&&!e.altKey){e.preventDefault();commitRoute(path);}}
  const navItems=[
   {id:'overview',label:'Обзор',icon:'overview',group:'main'},
   {id:'jobs',label:'Задания',icon:'jobs',group:'main'},
   {id:'sources',label:'Источники',icon:'sources',group:'main'},
   {id:'storages',label:'Хранилища',icon:'storages',group:'main'},
   {id:'history',label:'История копий',icon:'history',group:'history'},
   {id:'runs',label:'Журнал выполнения',icon:'runs',group:'history'},
   {id:'workload',label:'Расписание и загрузка',icon:'schedules',group:'history'},
   {id:'service-journal',label:'Журнал службы',icon:'journal',group:'history'},
   {id:'audit',label:'События безопасности',icon:'audit',group:'system'},
   {id:'settings',label:'Настройки',icon:'settings',group:'system'},
   {id:'about',label:'О программе',icon:'overview',group:'system'}
  ] as const;
  let busy = $state(false);
  let errorMessage = $state('');
  let notice = $state('');
  let username = $state('admin');
  let password = $state('');
  let bootstrapToken = $state('');
  let user = $state<User | null>(null);
  let health = $state<Health | null>(null);
  let identity = $state<Identity | null>(null);
  let events = $state<AuditEvent[]>([]);

  const roleName: Record<string, string> = {
    administrator: 'Администратор', backup_operator: 'Оператор копирования',
    restore_operator: 'Оператор восстановления', auditor: 'Аудитор', viewer: 'Наблюдатель'
  };
  let canAudit = $derived(user?.role === 'administrator' || user?.role === 'auditor');
  let isAdmin = $derived(user?.role === 'administrator');

  function describeError(error: unknown): string {
    if (error instanceof Error) {
      if (error.message === 'invalid credentials') return 'Неверные учётные данные или истёк срок действия токена.';
      if (error.message === 'Failed to fetch') return 'Нет соединения с BackupHub. Проверьте адрес и настройки HTTPS.';
      return error.message;
    }
    return 'Неизвестная ошибка';
  }
  async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
    const res = await fetch('/api/v1' + path, { ...init, credentials: 'same-origin' });
    const body: unknown = await res.json().catch(() => null);
    if (!res.ok) {
      const detail = body && typeof body === 'object' && 'error' in body ? String((body as {error: unknown}).error) : `HTTP ${res.status}`;
      throw new Error(detail);
    }
    return body as T;
  }
  function csrfCookie(): string {
    const cookie = document.cookie.split('; ').find((value) => value.startsWith('backuphub_csrf='));
    return cookie ? decodeURIComponent(cookie.slice('backuphub_csrf='.length)) : '';
  }
  function localDate(input: string): string {
    const parsed = new Date(input);
    return Number.isNaN(parsed.getTime()) ? input : parsed.toLocaleString('ru-RU');
  }
  async function initialize() {
    busy = true; errorMessage = '';
    try {
      const status = await request<SetupStatus>('/setup/status');
      if (status.setup_required) { view = 'bootstrap'; return; }
      try {
        user = await request<User>('/auth/me');
        view = 'dashboard';
        await refreshDashboard();
      } catch {
        user = null; view = 'login';
      }
    } catch (err) { errorMessage = describeError(err); view = 'error'; }
    finally { busy = false; }
  }
  async function createAdministrator() {
    busy = true; errorMessage = '';
    try {
      await request<User>('/setup/admin', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({bootstrap_token: bootstrapToken, username, password})
      });
      bootstrapToken = ''; password = '';
      notice = 'Администратор создан. Войдите с выбранным логином и паролем.';
      view = 'login';
    } catch (err) { errorMessage = describeError(err); }
    finally { busy = false; }
  }
  async function login() {
    busy = true; errorMessage = ''; notice = '';
    try {
      const response = await request<{user: User}>('/auth/login', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({username, password})
      });
      user = response.user; password = ''; view = 'dashboard';
      await refreshDashboard();
    } catch (err) { errorMessage = describeError(err); }
    finally { busy = false; }
  }
  async function refreshDashboard() {
    try {
      health = await request<Health>('/health');
      identity = await request<Identity>('/system/identity');
      if (canAudit) {
        const response = await request<AuditList>('/audit?limit=20');
        events = response.events;
      }
    } catch (err) { errorMessage = describeError(err); }
  }
  async function logout() {
    if(!guard())return;
    busy = true; errorMessage = '';
    try {
      await fetch('/api/v1/auth/logout', {
        method: 'POST', credentials: 'same-origin', headers: { 'X-BackupHub-CSRF': csrfCookie() }
      }).then((response) => { if (!response.ok) throw new Error(`HTTP ${response.status}`); });
      user = null; identity = null; events = []; viewState.clear();Object.assign(listState,{jobSearch:"",jobStatus:"",jobSourceFilter:"",jobStorageFilter:"",sourceSearch:"",sourceKindFilter:"",sourceAccessFilter:"",listOrder:"asc"});Object.assign(workloadState,{mode:"plan",day:0,hour:0,initialized:false}); commitRoute('/overview',{replace:true,force:true}); view = 'login';
    } catch (err) { errorMessage = describeError(err); }
    finally { busy = false; }
  }
  async function pollHealth(){try{health=await request<Health>('/health',{cache:'no-store'});}catch{health=null;}}
  onMount(() => {
   history.replaceState({bhIndex:routeIndex,bhReturn:returnTo,bhPrevious:history.state?.bhPrevious},'', '#'+route.path);
   window.addEventListener('popstate',onHistory);window.addEventListener('hashchange',onHistory);window.addEventListener('beforeunload',beforeUnload);
   void initialize();void pollHealth();
   const poll=setInterval(()=>void pollHealth(),15000);
   return ()=>{clearInterval(poll);window.removeEventListener('popstate',onHistory);window.removeEventListener('hashchange',onHistory);window.removeEventListener('beforeunload',beforeUnload);};
  });
  const frontendCommit=import.meta.env.VITE_BUILD_COMMIT||'dev';
  const github='https://github.com/mirivlad/BackupHub';

</script>

{#if view === 'loading'}
  <main class="center-screen"><div class="loading-card"><img class="brand-icon" src="/logo.svg" alt=""/><h1>BackupHub</h1><p>Подключение к серверу…</p></div></main>
{:else if view === 'error'}
  <main class="center-screen"><section class="auth-card"><img class="brand-icon" src="/logo.svg" alt=""/><h1>Не удалось подключиться</h1><p class="error" role="alert">{errorMessage}</p><button onclick={() => void initialize()} disabled={busy}>Повторить попытку</button></section></main>
{:else if view === 'bootstrap' || view === 'login'}
  <main class="center-screen">
    <section class="auth-card">
      <div class="brandline"><img class="brand-icon" src="/logo.svg" alt=""/><div><span class="wordmark">BackupHub</span><span class="brand-caption">Система резервного копирования</span></div></div>
      {#if view === 'bootstrap'}
        <span class="eyebrow">ПЕРВОНАЧАЛЬНАЯ НАСТРОЙКА</span>
        <h1>Создание администратора</h1>
        <p class="secondary">На этом сервере ещё нет администратора. Выполните <code>backuphub bootstrap</code> и введите полученный одноразовый токен. Если администратор уже создавался, проверьте каталог данных запущенного сервиса.</p>
        <form onsubmit={(event) => { event.preventDefault(); void createAdministrator(); }}>
          <label for="bootstrap-token">Одноразовый токен</label>
          <input id="bootstrap-token" type="password" bind:value={bootstrapToken} autocomplete="off" required placeholder="Токен с сервера" />
          <label for="setup-user">Имя администратора</label>
          <input id="setup-user" bind:value={username} autocomplete="username" minlength="3" maxlength="64" required />
          <label for="setup-password">Пароль</label>
          <input id="setup-password" type="password" bind:value={password} autocomplete="new-password" minlength="8" required placeholder="Не менее 8 символов" />
          {#if errorMessage}<p class="error" role="alert">{errorMessage}</p>{/if}
          <button type="submit" disabled={busy}>{busy ? 'Сохранение…' : 'Создать администратора'}</button>
        </form>
      {:else}
        <span class="eyebrow">УПРАВЛЕНИЕ РЕЗЕРВНЫМИ КОПИЯМИ</span>
        <h1>Вход в систему</h1>
        <p class="secondary">Используйте учётную запись администратора BackupHub.</p>
        <form onsubmit={(event) => { event.preventDefault(); void login(); }}>
          <label for="login-user">Имя пользователя</label>
          <input id="login-user" bind:value={username} autocomplete="username" required />
          <label for="login-password">Пароль</label>
          <input id="login-password" type="password" bind:value={password} autocomplete="current-password" required />
          {#if notice}<p class="notice" role="status">{notice}</p>{/if}
          {#if errorMessage}<p class="error" role="alert">{errorMessage}</p>{/if}
          <button type="submit" disabled={busy}>{busy ? 'Проверка…' : 'Войти'}</button>
        </form>
      {/if}

    <footer class="auth-footer">BackupHub · v{health?.version??'—'} · <a href={github} target="_blank" rel="noopener noreferrer">GitHub</a></footer>
    </section>
  </main>
{:else}
  <div class="shell">
   <aside class="sidebar">
    <div class="brandline"><img class="brand-icon" src="/logo.svg" alt=""/><div><span class="wordmark">BackupHub</span><span class="brand-caption">Центр резервного копирования</span></div></div>
    <div class="sidebar-navigation">
     {#each ['main','history','system'] as group}
      <p class="side-section">{group==='main'?'УПРАВЛЕНИЕ':group==='history'?'МОНИТОРИНГ':'СИСТЕМА'}</p>
      {#each navItems.filter(item=>item.group===group && (item.id!=='audit'||canAudit) && (!(item.id==='settings'||item.id==='service-journal')||isAdmin)) as item (item.id)}
       <a class="nav-button" href={'#/'+item.id} class:active={activeTab===item.id} aria-label={item.label} aria-current={activeTab===item.id?'page':undefined} onclick={(e)=>link(e,'/'+item.id)}><NavIcon name={item.icon} size={18}/><span>{item.label}</span></a>
      {/each}
     {/each}
    </div>
    <div class="sidebar-bottom"><span class="side-status-dot" class:offline={health?.service!=='running'}></span><span>{health?.service==='running'?'Сервер доступен':'Состояние неизвестно'}</span></div>
   </aside>
   <div class="content-shell">
    <header class="topbar"><nav class="breadcrumbs" aria-label="Хлебные крошки"><a href="#/overview" onclick={(e)=>link(e,'/overview')}>BackupHub</a><span>/</span>{#if route.editor||route.sourceId||route.snapshotId||route.storageCheck}<a href={'#/'+activeTab} onclick={(e)=>link(e,'/'+activeTab)}>{navItems.find(i=>i.id===activeTab)?.label}</a><span>/</span>{#if route.snapshotId&&route.sourceId}<a href={'#/sources/'+route.sourceId+'/copies'} onclick={(e)=>link(e,'/sources/'+route.sourceId+'/copies')}>Копии источника</a><span>/</span>{/if}<strong aria-current="page">{pageTitle|| (route.editor==='new'?'Создание':route.editor?'Редактирование':route.snapshotId?'Снимок':route.storageCheck?'Проверки':'Источник')}</strong>{:else}<strong aria-current="page">{navItems.find(i=>i.id===activeTab)?.label??'Обзор'}</strong>{/if}</nav><div class="topbar-user"><div class="user-avatar">{user?.username.slice(0,1).toUpperCase()}</div><div class="user-title"><strong>{user?.username}</strong><small>{roleName[user?.role??'']??user?.role}</small></div><button class="logout-button" title="Выйти" aria-label="Выйти" onclick={()=>void logout()} disabled={busy}><NavIcon name="logout"/></button></div></header>
    <main class="dashboard" tabindex="-1">
     {#if errorMessage}<div class="error" role="alert">{errorMessage}</div>{/if}
     {#if route.invalid||!routeAllowed(route,user?.role??'')}
      <section class="detail-card"><h1>{route.invalid?'Страница не найдена':'Нет доступа'}</h1><button class="outline" onclick={()=>navigate('overview')}>К обзору</button></section>
     {:else if activeTab==='about'}
      <section class="detail-card"><div class="brandline"><img class="brand-icon" src="/logo.svg" alt=""/><h1>BackupHub</h1></div><p>Свободная self-hosted система резервного копирования.</p><dl class="about-info"><dt>Версия сервера</dt><dd>{health?.version??'Недоступна'}</dd><dt>Коммит сервера</dt><dd><code>{health?.build_commit||'Не указан'}</code></dd><dt>Коммит интерфейса</dt><dd><code>{frontendCommit}</code></dd><dt>Схема каталога</dt><dd>{identity?.schema_version??'—'}</dd></dl><a href={github} target="_blank" rel="noopener noreferrer">Репозиторий GitHub</a> · <a href={github+'/blob/main/README.md'} target="_blank" rel="noopener noreferrer">Документация</a></section>
     {:else if activeTab==='settings' && isAdmin}
      <SettingsPane {registerGuard}/>
     {:else if activeTab==='service-journal' && isAdmin}
      <ServiceJournal/>
     {:else if activeTab==='workload'}
      <Workload onEditJob={isAdmin?editScheduledJob:undefined}/>
     {:else if activeTab==='audit' && canAudit}
      <div class="workspace-header"><div><span class="eyebrow">БЕЗОПАСНОСТЬ</span><h1>События безопасности</h1><p class="secondary">Изменения конфигурации и действия пользователей.</p></div><button class="outline" onclick={()=>void refreshDashboard()}>Обновить</button></div>
      <section class="detail-card">
       {#if events.length===0}<p class="secondary">Пока нет событий.</p>{:else}<div class="table-scroll"><table><thead><tr><th>Время</th><th>Действие</th><th>Объект</th><th>Пользователь</th></tr></thead><tbody>{#each events as event(event.id)}<tr><td>{localDate(event.at)}</td><td>{event.action}</td><td>{event.resource}</td><td><code>{event.actor.slice(0,12)}</code></td></tr>{/each}</tbody></table></div>{/if}
      </section>
     {:else}
      <BackupPane {route} role={user?.role??''} onNavigate={navigate} navigatePath={commitRoute} {backTo} {registerGuard} onPageTitle={(value)=>pageTitle=value}/>
     {/if}
    </main>
    <footer class="app-footer"><span>BackupHub · v{health?.version??'—'} · build {health?.build_commit?.slice(0,12)||'не указан'}{#if health?.build_commit&&frontendCommit!=='dev'&&health.build_commit!==frontendCommit} <span class="build-warning">Интерфейс другой сборки — обновите страницу</span>{/if}</span><nav aria-label="Информация о проекте"><a href="#/about" onclick={(e)=>link(e,'/about')}>О программе</a><a href={github} target="_blank" rel="noopener noreferrer">GitHub</a></nav></footer>
   </div>
  </div>
{/if}
