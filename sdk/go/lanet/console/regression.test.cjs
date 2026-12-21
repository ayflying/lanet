const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const path = require('node:path');
const html = fs.readFileSync(path.join(__dirname, 'index.html'), 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
new vm.Script(script); // Parse the entire embedded script, not just the exercised functions.
function extract(start, end) { return script.slice(script.indexOf(start), script.indexOf(end, script.indexOf(start))); }
const elements = {};
const el = id => elements[id] ||= { value: '', style: {}, textContent: '', innerHTML: '' };
const ctx = vm.createContext({ $: el, esc: s => String(s).replaceAll('&', '&amp;').replaceAll('<', '&lt;').replaceAll('"', '&quot;'), relTime: () => '刚刚', mdLite: s => s, Date, TextEncoder, window: { addEventListener() {} }, document: { addEventListener() {} } });
vm.runInContext('let S; let updInfo;\n' + extract('function compareMemberActivity', 'function switchTab') + extract('function fmtCheckedAt', 'async function onUpdateClick'), ctx);
vm.runInContext(`S = {members: [{peer_id:'peer1', virtual_ip:'10.7.1.2', virtual_ipv6:'fd00:6c61:6e65::1234', online:true}]}; renderMembers();`, ctx);
assert.match(el('members').innerHTML, /10\.7\.1\.2/);
let copiedIPv4;
ctx.copyText = text => { copiedIPv4 = text; };
const ipv4Click = el('members').innerHTML.match(/onclick="(copyText\('10\.7\.1\.2', this\))"/);
assert.ok(ipv4Click, 'IPv4 must have a copy handler');
vm.runInContext(ipv4Click[1], ctx);
assert.equal(copiedIPv4, '10.7.1.2');
assert.match(el('members').innerHTML, /fd00:6c61:6e65::1234/);
assert.match(el('members').innerHTML, /class="m-ipv6"/);
el('mSearch').value = 'FD00:6C61';
assert.equal(vm.runInContext('filteredMembers().length', ctx), 1);
el('mSearch').value = '';
vm.runInContext('delete S.members[0].virtual_ipv6; renderMembers();', ctx);
assert.doesNotMatch(el('members').innerHTML, /undefined|class="m-ipv6"/);
vm.runInContext('delete S.members[0].virtual_ip; renderMembers();', ctx);
assert.doesNotMatch(el('members').innerHTML, /onclick="copyText/);
vm.runInContext(extract('function seedSpecCheck', '// bootstrapPasteHint') + extract('function copySeedMine', '// ---- 连接种子') + extract('function renderSeed', 'let cfg'), ctx);
const seeds = ['/ip4/43.136.124.167/tcp/4001/p2p/12D3KooWD1RmFbKp7sEmmeRepvQnfpZcLRxQXXGabin21k5zm8Kf', '/ip4/43.136.124.167/udp/4001/quic-v1/p2p/12D3KooWD1RmFbKp7sEmmeRepvQnfpZcLRxQXXGabin21k5zm8Kf'];
ctx.autoGrow = () => {}; ctx.flash = () => {}; let copied;
ctx.copyText = text => { copied = text; };
ctx.seeds = seeds;
vm.runInContext('S.seed_addrs = seeds; renderSeed(); copySeedMine();', ctx);
assert.equal(copied, el('seedMine').value);
assert.match(html, /<textarea id="cBootstrap"/);
for (const separator of ['\n', '\r\n', ' ', '\t', ',']) {
  el('cBootstrap').value = seeds.join(separator);
  assert.equal(vm.runInContext("seedSpecCheck($('cBootstrap').value)", ctx), '');
  const submission = script.match(/bootstrap: ([^\n]+),/)[1];
  assert.equal(vm.runInContext(submission, ctx), seeds.join(','));
}
vm.runInContext(`S.members = [{peer_id:'never',virtual_ip:'10.7.0.1',online:false},{peer_id:'old',virtual_ip:'10.7.0.2',online:false,last_seen:100},{peer_id:'recent',virtual_ip:'10.7.0.3',online:false,last_seen:200},{peer_id:'online',virtual_ip:'10.7.0.4',online:true}];`, ctx);
assert.equal(vm.runInContext('filteredMembers().map(m => m.peer_id).join(",")', ctx), 'online,recent,old,never');
vm.runInContext('renderMembers()', ctx);
assert.match(el('members').innerHTML, /无已验证活跃记录/);
const test = require('node:test');
test('link totals ignore search filters and exclude stale offline paths', () => {
  vm.runInContext(`S.members = [
    {peer_id:'a', online:true, path:'direct'}, {peer_id:'b', online:true, path:'relay'},
    {peer_id:'c', online:true}, {peer_id:'d', online:false, path:'relay'}
  ];`, ctx);
  for (const [filter, expected] of [['direct','a'], ['relay','b'], ['offline','d']]) {
    el('mFilter').value = filter;
    vm.runInContext('renderMembers()', ctx);
    assert.equal(vm.runInContext('filteredMembers().map(m => m.peer_id).join(",")', ctx), expected);
    assert.deepEqual(['nOnline','nDirect','nRelay','nOffline'].map(id => el(id).textContent), [3,1,1,1]);
  }
  el('mFilter').value = 'all';
});
test('log snapshot loads once and jumps to the end only when requested', async () => {
  const output = el('logOutput');
  output.scrollHeight = 2000;
  let scrollWrites = 0;
  Object.defineProperty(output, 'scrollTop', { set(value) {
    assert.equal(value, output.scrollHeight);
    scrollWrites++;
  }});
  el('pLogs').classList = { contains: () => true };
  ctx.AbortController = AbortController;
  const requests = [];
  ctx.fetch = async url => {
    requests.push(url);
    return { ok: true, json: async () => ['<script>test</script>', 'latest'] };
  };
  await vm.runInContext('refreshLogs()', ctx);
  assert.deepEqual(requests, ['/api/logs']);
  assert.equal(output.textContent, '<script>test</script>\nlatest');
  assert.equal(scrollWrites, 1);
  await vm.runInContext('refreshLogs()', ctx);
  assert.equal(scrollWrites, 2);
  await vm.runInContext('clearConsoleLogs()', ctx);
  assert.deepEqual(requests, ['/api/logs', '/api/logs', '/api/logs/clear']);
  assert.equal(output.textContent, '');
  assert.equal(scrollWrites, 2);
  let finish;
  ctx.fetch = () => new Promise(resolve => { finish = resolve; });
  const pending = vm.runInContext('refreshLogs()', ctx);
  vm.runInContext('releaseLogs()', ctx);
  finish({ ok: true, json: async () => ['stale'] });
  await pending;
  assert.equal(output.textContent, '');
  assert.equal(scrollWrites, 2);
});
