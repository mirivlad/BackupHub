export type Section = 'overview'|'jobs'|'sources'|'storages'|'history'|'runs'|'audit'|'settings'|'workload'|'service-journal'|'about';
export type SourceTab = 'copies'|'jobs'|'runs'|'properties';
export type Route = {path:string;section:Section;editor?:'new'|'edit';retention?:boolean;id?:string;sourceId?:string;sourceTab?:SourceTab;snapshotId?:string;storageCheck?:string;invalid?:boolean};
const sections = ['overview','jobs','sources','storages','history','runs','audit','settings','workload','service-journal','about'];
const idPattern=/^[a-zA-Z0-9_-]{1,128}$/;
export function parseRoute(input:string):Route{
 const path=input.replace(/^#/,'').replace(/\/$/,'')||'/overview';
 const parts=path.split('/').slice(1);
 const [section,id,sub,extra,snapshot]=parts;
 const invalid:Route={path,section:'overview',invalid:true};
 if(!path.startsWith('/')||!sections.includes(section)&&section!=='snapshots')return invalid;
 if(parts.length===1)return section==='snapshots'?invalid:{path,section:section as Section};
 if(!idPattern.test(id))return invalid;
 if(section==='jobs'||section==='sources'){
  if(id==='new'&&parts.length===2)return {path,section,editor:'new'};
  if(sub==='edit'&&parts.length===3)return {path,section,editor:'edit',id};
 }
 if(section==='jobs'&&sub==='retention'&&parts.length===3)return {path,section,id,retention:true};
 if(section==='sources'&&['copies','jobs','runs','properties'].includes(sub)){
  if(parts.length===3)return {path,section,sourceId:id,sourceTab:sub as SourceTab};
  if(sub==='copies'&&extra==='snapshot'&&idPattern.test(snapshot)&&parts.length===5)return {path,section,sourceId:id,sourceTab:'copies',snapshotId:snapshot};
 }
 if((section==='history'||section==='snapshots')&&parts.length===2)return {path,section:'history',snapshotId:id};
 if(section==='storages'&&id==='new'&&parts.length===2)return {path,section,editor:'new'};
 if(section==='storages'&&sub==='checks'&&parts.length===3)return {path,section,storageCheck:id};
 return invalid;
}
export function parentPath(route:Route):string{
 if(route.snapshotId&&route.sourceId)return '/sources/'+route.sourceId+'/copies';
 if(route.snapshotId)return '/history';
 if(route.editor||route.sourceId||route.storageCheck||route.retention)return '/'+route.section;
 return '/overview';
}
export type NavigateOptions={replace?:boolean;returnTo?:string;force?:boolean};
export type Navigate=(path:string,options?:NavigateOptions)=>void;
export function routeAllowed(route:Route,role:string){
 if(route.invalid)return false;
 if((route.editor||route.retention)&&role!=='administrator')return false;
 if(['settings','service-journal'].includes(route.section)&&role!=='administrator')return false;
 if(route.section==='audit'&&!['administrator','auditor'].includes(role))return false;
 return true;
}

// Ephemeral view state only; never persist credentials or forms.
export const viewState=new Map<string,{historySource:string;repositoryFilter:string;verificationFilter:string;dateFrom:string;dateTo:string;sortOrder:string;groupSources:boolean;page:number}>();

export const listState={jobSearch:'',jobStatus:'',jobSourceFilter:'',jobStorageFilter:'',sourceSearch:'',sourceKindFilter:'',sourceAccessFilter:'',listOrder:'asc'};

export const workloadState={mode:"plan" as "plan"|"actual",day:0,hour:0,initialized:false};

export const journalState={type:'',state:'',from:'',to:'',job:'',source:'',storage:'',sort:'time_desc',page:0};
