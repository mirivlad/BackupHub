<script lang="ts">
 import {onMount,tick,type Snippet} from 'svelte';
 import NavIcon from './NavIcon.svelte';
 let {children,label='Другие действия'}:{children:Snippet;label?:string}=$props();
 let trigger:HTMLButtonElement;
 let panel:HTMLDivElement;
 let opened=$state(false);
 function close(){if(panel?.matches(':popover-open'))panel.hidePopover();opened=false;}
 async function toggle(){
  if(opened){close();return;}
  if(typeof panel.showPopover!=='function')return;
  panel.showPopover();opened=true;await tick();
  const r=trigger.getBoundingClientRect(),box=panel.getBoundingClientRect();
  panel.style.left=Math.max(8,Math.min(innerWidth-box.width-8,r.right-box.width))+'px';
  panel.style.top=(r.bottom+box.height+8<=innerHeight?r.bottom+4:Math.max(8,r.top-box.height-4))+'px';
  panel.querySelector<HTMLElement>('button:not(:disabled)')?.focus({preventScroll:true});
 }
 function toggled(){opened=panel.matches(':popover-open');}
 onMount(()=>{
  const dismiss=()=>close();
  panel.addEventListener('click',dismiss);
  window.addEventListener('resize',dismiss);window.addEventListener('scroll',dismiss,true);
  return()=>{panel.removeEventListener('click',dismiss);window.removeEventListener('resize',dismiss);window.removeEventListener('scroll',dismiss,true);};
 });
</script>
<button type="button" class="outline more-trigger" aria-label={label} aria-expanded={opened} bind:this={trigger} onclick={()=>void toggle()} title={label}><NavIcon name="more" size={20}/></button>
<div class="more-panel" popover="auto" bind:this={panel} ontoggle={toggled} role="group" aria-label={label}>
 {@render children()}
</div>
<style>
 .more-trigger{display:inline-flex;align-items:center;justify-content:center;min-height:34px;width:36px;padding:5px}
 .more-panel{position:fixed;inset:auto;margin:0;padding:6px;border:1px solid var(--line);border-radius:8px;background:#fff;color:var(--text);box-shadow:0 6px 24px #13243b30;min-width:160px;max-width:calc(100vw - 16px)}
 .more-panel:popover-open{display:grid;gap:4px}
 .more-panel :global(button){display:flex;align-items:center;gap:9px;width:100%;text-align:left;margin:0!important;padding:8px;white-space:normal}
</style>
