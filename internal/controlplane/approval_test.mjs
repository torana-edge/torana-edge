import {test} from 'node:test';
import assert from 'node:assert/strict';
import {readFileSync} from 'node:fs';
import {runInNewContext} from 'node:vm';
function setup() {
  const nodes=[];
  const previousFocus={isConnected:true, focus(){this.restored=true;}};
  function createElement(tag) {
    const node={tag, children:[], events:{}, append(...children){this.children.push(...children);},
      appendChild(child){this.children.push(child);}, setAttribute(){}, focus(){},
      querySelector(tag){return this.children.find(child=>child.tag===tag);},
      addEventListener(name, fn){this.events[name]=fn;}, showModal(){this.open=true;},
      close(){this.open=false;this.events.close();}, remove(){this.removed=true;},
      getBoundingClientRect(){return {left:10,top:10,right:200,bottom:200};},
      get childElementCount(){return this.children.length;}};
    nodes.push(node);return node;
  }
  const document={createElement,activeElement:previousFocus,body:createElement('body')};
  const context={document,URL};
  runInNewContext(readFileSync(new URL('./dist/approval.js',import.meta.url),'utf8'),context);
  return {api:context.ToranaApproval,nodes,previousFocus,context};
}
const review={name:'<img src=x onerror=alert(1)>',digest:'sha256:abc',permissions:['env.file_append'],failureMode:'pass',requirements:'',conflicts:'',resources:{files:{'usage.jsonl':{max_bytes:16777216,retained_files:5}}}};
test('approval requires an explicit click; cancel restores focus and permits reopening',async()=>{
  const app=setup();const result=app.api.confirm(review);
  assert.equal(await app.api.confirm(review),false);
  app.nodes.find(n=>n.textContent==='Cancel').events.click();
  assert.equal(await result,false);
  assert.equal(app.previousFocus.restored,true);
  assert.equal(app.nodes.find(n=>n.tag==='dialog').removed,true);
  const second=app.api.confirm(review);
  app.nodes.filter(n=>n.textContent==='Approve and enable').at(-1).events.click();
  assert.equal(await second,true);
});
test('native Escape/close and backdrop dismissal never grant approval',async()=>{
  for(const backdrop of [false,true]) {
    const app=setup();const result=app.api.confirm(review);const dialog=app.nodes.find(n=>n.tag==='dialog');
    if(backdrop) dialog.events.click({target:dialog,clientX:0,clientY:0}); else dialog.close();
    assert.equal(await result,false);
  }
});
test('untrusted plugin labels are text and exact grant remains available',async()=>{
  const app=setup();const result=app.api.confirm(review);
  assert.equal(app.nodes.some(n=>n.textContent==='Model data sharing'),false);
  assert.equal(app.nodes.some(n=>Object.hasOwn(n,'innerHTML')),false);
  const raw=app.nodes.find(n=>n.tag==='pre').textContent;
  assert.deepEqual(JSON.parse(raw),{digest:review.digest,permissions:review.permissions,...review.resources});
  assert.ok(app.nodes.some(n=>n.textContent?.includes('16,777,216 bytes')));
  app.nodes.find(n=>n.tag==='dialog').close();await result;
});

test('binding and approval show what goes to the selected origin without exposing credentials', async () => {
  const {context, nodes} = setup();
  const detail = {};
  const fields = {
    '.model-binding-summary': {},
    '.model-binding-provider': {value:'remote'},
    '.model-binding-model': {value:''},
    '.model-binding-path': {value:''},
  };
  const row = {dataset:{modelService:'scan'}, querySelector:key => fields[key] || {value:'512'}};
  const input = {closest:() => row};
  Object.assign(context.document, {
    addEventListener(){},
    getElementById:id => id === 'pluginDetail' ? detail : {dataset:{plugin:'example'}},
    querySelectorAll:selector => selector.endsWith('.model-binding-enabled:checked') ? [input] : [],
  });
  const html = readFileSync(new URL('./dist/index.html',import.meta.url),'utf8');
  runInNewContext(html.match(/<script>([\s\S]+?)<\/script>/)[1], context);
  runInNewContext(`
    settingsCfg = {providers:{
      remote:{url:'https://user:secret@models.example:8443/private-path?q=secret',format:'openai',auth:{mode:'credential',credential:'private-ref'},default_model:'small<model>'},
      local:{url:'http://localhost:11434/v1',format:'openai',auth:{mode:'none'}},
    }};
    pluginByName.example = {name:'example',digest:'sha256:abc',model_services:[{name:'scan',required:true}]};
    approvalMap.example = {digest:'sha256:abc',model_services:{scan:{provider:'remote'}}};
    renderPluginDetail('example');
  `,context);
  assert.match(detail.innerHTML,/Model data sharing/);
  assert.match(detail.innerHTML,/private conversation text, tool output/);
  assert.match(detail.innerHTML,/up to five recent user or assistant messages \(up to 500 source bytes each\)/);
  assert.match(detail.innerHTML,/https:\/\/models.example:8443\) · small&lt;model&gt;/);
  assert.doesNotMatch(detail.innerHTML,/secret|private-path|private-ref|small<model>/);
  fields['.model-binding-provider'].value='local';
  fields['.model-binding-model'].value='override';
  context.syncModelBindingSummary(input);
  assert.match(fields['.model-binding-summary'].textContent,/http:\/\/localhost:11434\) · override/);
  fields['.model-binding-provider'].value='remote';
  const result = context.enablePlugin('example');
  const visible = nodes.filter(n => n.tag !== 'pre').map(n=>n.textContent).join(' ');
  assert.match(visible,/Model data sharing.*private conversation text, tool output/);
  assert.match(visible,/scan → remote \(https:\/\/models.example:8443\) · override · up to 512 input bytes/);
  assert.doesNotMatch(nodes.map(n=>n.textContent).join(' '),/secret|private-path|private-ref/);
  assert.equal(nodes.find(n=>n.tag==='pre').textContent.includes('models.example'),false);
  nodes.find(n=>n.textContent==='Cancel').events.click();
  assert.equal(await result,false);
});
