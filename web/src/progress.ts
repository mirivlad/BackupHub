import {formatDuration} from './duration';

export type ProgressState='pending'|'running'|'done'|'failed'|'skipped'|'interrupted';
export type ProgressPhase={
 key:string;state:ProgressState;detail?:string;started_at?:string;finished_at?:string;last_progress_at?:string;
 bytes?:number;files?:number;total_bytes?:number;total_files?:number;percent?:number;speed_bps?:number;eta_seconds?:number;current_path?:string;
};
export type BackupProgress={
 version:number;phase?:string;phases:ProgressPhase[];source_kind?:string;transport?:string;updated_at:string;final?:boolean;outcome?:string;
 new_data_bytes?:number;new_data_packed_bytes?:number;files_new?:number;files_changed?:number;files_unmodified?:number;
};

export function phaseLabel(key:string):string{
 return ({prepare:'Подключение и подготовка',read:'Получение данных',restic:'Запись в Restic',verify:'Проверка данных',publish:'Публикация'} as Record<string,string>)[key]??key;
}
export function phaseStateLabel(state:ProgressState):string{
 return ({pending:'Ожидает',running:'Выполняется',done:'Готово',failed:'Ошибка',skipped:'Не требуется',interrupted:'Прервано'} as Record<string,string>)[state]??state;
}
export function phaseTone(state:ProgressState):string{
 if(state==='done')return 'good-state';
 if(state==='failed')return 'error-state';
 if(state==='interrupted'||state==='skipped')return 'muted';
 if(state==='running')return 'active-state';
 return 'pending-state';
}
export function findPhase(progress:BackupProgress|undefined|null,key:string):ProgressPhase|undefined{
 return progress?.phases?.find(phase=>phase.key===key);
}
export function activePhase(progress:BackupProgress|undefined|null):ProgressPhase|undefined{
 if(!progress?.phases?.length)return undefined;
 if(progress.final)return undefined;
 return progress.phases.find(phase=>phase.state==='running') ?? progress.phases.find(phase=>phase.key===progress.phase) ?? progress.phases.find(phase=>phase.state==='pending');
}
export function readPhaseLabel(progress:BackupProgress):string{
 if(progress.transport==='staging'){
  if(['smb','smb1'].includes(progress.source_kind??''))return 'Получено по SMB';
  if(progress.source_kind==='sftp')return 'Получено по SFTP';
  if(['postgres','postgres_1c'].includes(progress.source_kind??''))return 'Получено от СУБД';
 }
 return 'Прочитано из источника';
}
export function formatBytes(value:number|undefined|null):string{
 if(value===undefined||value===null||!Number.isFinite(value)||value<0)return '—';
 if(value<1024)return new Intl.NumberFormat('ru-RU',{maximumFractionDigits:0}).format(value)+' Б';
 const units=['КиБ','МиБ','ГиБ','ТиБ','ПиБ'];
 let amount=value/1024;
 let unit=0;
 while(amount>=1024&&unit<units.length-1){amount/=1024;unit++;}
 return new Intl.NumberFormat('ru-RU',{maximumFractionDigits:1}).format(amount)+' '+units[unit];
}
export function formatSpeed(bps:number|undefined):string{
 if(!bps||bps<=0||!Number.isFinite(bps))return '';
 return formatBytes(bps)+'/с';
}
export function formatETA(seconds:number|undefined):string{
 if(seconds===undefined||!Number.isFinite(seconds)||seconds<0)return '';
 return formatDuration(seconds*1000);
}
export function formatAge(iso:string|undefined,now:number):string{
 if(!iso)return '';
 const at=Date.parse(iso);
 if(Number.isNaN(at))return '';
 const seconds=Math.max(0,Math.floor((now-at)/1000));
 if(seconds<1)return 'только что';
 if(seconds<60)return seconds+' с назад';
 const minutes=Math.floor(seconds/60);
 if(minutes<60)return minutes+' мин '+(seconds%60)+' с назад';
 const hours=Math.floor(minutes/60);
 return hours+' ч '+(minutes%60)+' мин назад';
}
export function formatTime(iso:string|undefined):string{
 if(!iso)return '—';
 const d=new Date(iso);
 return Number.isNaN(d.getTime())?'—':d.toLocaleTimeString('ru-RU',{hour:'2-digit',minute:'2-digit',second:'2-digit'});
}
export function phaseDuration(phase:ProgressPhase):string{
 if(!phase.started_at)return '';
 const start=Date.parse(phase.started_at);
 const end=phase.finished_at?Date.parse(phase.finished_at):undefined;
 if(Number.isNaN(start))return '';
 if(end===undefined)return '';
 if(Number.isNaN(end)||end<start)return '';
 return formatDuration(end-start);
}
export function outcomeLabel(outcome:string|undefined):string{
 return ({completed:'Успешно',failed:'Ошибка',interrupted:'Прервано',cancelled:'Отменено'} as Record<string,string>)[outcome??'']??'';
}
export function progressPercentText(phase:ProgressPhase):string{
 let ratio:number|undefined;
 if(phase.total_bytes!==undefined&&phase.total_bytes!==null&&Number.isFinite(phase.total_bytes)&&phase.total_bytes>0){
  ratio=(phase.bytes??0)/phase.total_bytes;
 }else if(phase.total_files!==undefined&&phase.total_files!==null&&Number.isFinite(phase.total_files)&&phase.total_files>0){
  ratio=(phase.files??0)/phase.total_files;
 }
 if(ratio===undefined||!Number.isFinite(ratio))return '';
 return Math.round(Math.min(1,Math.max(0,ratio))*100)+'%';
}
export const PROGRESS_STALE_MS=10000;
export function isPhaseStale(phase:ProgressPhase,now:number):boolean{
 if(phase.state!=='running')return false;
 if(!phase.last_progress_at)return true;
 const at=Date.parse(phase.last_progress_at);
 return Number.isNaN(at)||now-at>PROGRESS_STALE_MS;
}
export function shortPath(value:string|undefined,limit=140):string{
 if(!value)return '';
 const chars=Array.from(value);
 return chars.length<=limit?value:chars.slice(0,limit-1).join('')+'…';
}
