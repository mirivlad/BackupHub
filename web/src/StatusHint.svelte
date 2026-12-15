<script lang="ts">
 import NavIcon from './NavIcon.svelte';
 let {icon,tone='muted',label}:{icon:string;tone?:string;label:string}=$props();
 let trigger:HTMLButtonElement;
 let panel:HTMLDivElement;
 function show(){if(!panel||typeof panel.showPopover!=='function')return;if(!panel.matches(':popover-open'))panel.showPopover();const r=trigger.getBoundingClientRect(),b=panel.getBoundingClientRect();panel.style.left=Math.max(8,Math.min(innerWidth-b.width-8,r.left))+'px';panel.style.top=(r.bottom+b.height+8<innerHeight?r.bottom+6:Math.max(8,r.top-b.height-6))+'px';}
 function hide(){if(panel?.matches(':popover-open'))panel.hidePopover();}
</script>
<button type="button" class={'status status-icon '+tone} aria-label={label} title={label} bind:this={trigger} onclick={show} onfocus={()=>{if(trigger.matches(':focus-visible'))show();}} onblur={hide}><NavIcon name={icon} size={17}/></button>
<div class="status-hint" popover="auto" bind:this={panel} role="tooltip" onmouseleave={hide}>{label}</div>
<style>
 .status-icon{display:inline-flex;align-items:center;justify-content:center;min-height:30px;min-width:32px;padding:5px 7px;border:0;cursor:help;vertical-align:middle}
 .status-hint{position:fixed;inset:auto;margin:0;padding:10px 12px;border:1px solid var(--line);border-radius:8px;max-width:min(330px,calc(100vw - 16px));white-space:pre-line;background:#fff;color:var(--text);font-size:13px;box-shadow:0 6px 24px #13243b30}
</style>
