const assert = require('node:assert/strict')
const { readFileSync } = require('node:fs')
const { createRequire } = require('node:module')
const { resolve } = require('node:path')
const { test } = require('node:test')
const { runInNewContext } = require('node:vm')
const ts = require('typescript')
const compiler = require('vue-template-compiler')
const Vue = require('vue')
const { rooms, pinnedImage } = require('./fixtures/rooms-list.cjs')

const root = resolve(__dirname, '..')
const filename = resolve(root, 'src/components/RoomsList.vue')
const source = compiler.parseComponent(readFileSync(filename, 'utf8'))
const config = ts.readConfigFile(resolve(root, 'tsconfig.json'), ts.sys.readFile).config
const options = ts.convertCompilerOptionsFromJson(config.compilerOptions, root).options
const compiled = compiler.compileToFunctions(source.template.content)
const localRequire = createRequire(filename)
const action = Vue.extend({ props: ['action', 'roomId', 'disabled'] })
const nameRules = {}
runInNewContext(ts.transpileModule(readFileSync(resolve(root, 'src/utils/room-name.ts'), 'utf8'), {
  compilerOptions: { ...options, module: ts.ModuleKind.CommonJS },
}).outputText, { exports: nameRules })
const nekoImageUtils = {}
runInNewContext(ts.transpileModule(readFileSync(resolve(root, 'src/utils/neko-image.ts'), 'utf8'), {
  compilerOptions: { ...options, module: ts.ModuleKind.CommonJS },
}).outputText, { exports: nekoImageUtils })
const defaultAgentApi = {
  listAllAgentRequests: async () => [],
  listAllAgentKeys: async () => [],
  approveAgentRequest: async () => ({}),
  denyAgentRequest: async () => undefined,
  updateAgentKey: async (_room, _keyId, payload) => payload,
  revokeAgentKey: async () => undefined,
  agentErrorMessage: error => error.message,
}
const mocks = {
  '@/api/agent': defaultAgentApi,
  '@/utils/room-name': nameRules,
  '@/components/RoomActionBtn.vue': action,
  '@/components/RoomInfo.vue': Vue.extend({ props: ['roomId'] }),
  '@/components/AgentAccess.vue': Vue.extend({ props: ['roomName'] }),
}
function loadRoomsListComponent(agentOverrides = {}, globals = {}) {
  const modExports = {}
  const localMocks = {
    ...mocks,
    '@/api/agent': { ...defaultAgentApi, ...agentOverrides },
  }
  runInNewContext(ts.transpileModule(source.script.content, {
    compilerOptions: { ...options, module: ts.ModuleKind.CommonJS }, fileName: filename,
  }).outputText, {
    exports: modExports,
    require: name => localMocks[name] || localRequire(name),
    URLSearchParams,
    setInterval,
    clearInterval,
    ...globals,
  }, { filename })
  return modExports.default
}
const RoomsList = loadRoomsListComponent()
Vue.filter('timeago', value => 'relative ' + value)
const plain = value => JSON.parse(JSON.stringify(value))
const elements = nodes => nodes.filter(node => node.tag)
const text = node => node.text || (node.children || []).map(text).join('')
function list(usesMux = true, dispatch = async () => ({ id: 'new-room' }), propsData = {}) {
  return new RoomsList({
    ...compiled,
    propsData,
    beforeCreate() { this.$store = { state: { rooms, roomsConfig: { uses_mux: usesMux } }, dispatch } },
  })
}
function table(instance) { return elements(instance._render().children)[0] }
function slot(instance, name, item = rooms[0]) {
  return elements(table(instance).data.scopedSlots['item.' + name]({ item }))
}

test('room columns omit Neko image column and showImageColumn prop', () => {
  assert.doesNotMatch(source.template.content, /item\.neko_image/)
  assert.doesNotMatch(source.script.content, /showImageColumn|formatNekoImage/)
  for (const usesMux of [true, false]) {
    const instance = list(usesMux)
    assert.equal(instance.rooms, rooms)
    assert.equal(table(instance).data.attrs.items, rooms)
    assert.equal(table(instance).data.scopedSlots['item.neko_image'], undefined)
    assert.deepEqual(plain(instance.headers.map(header => header.value)), [
      'url', 'name', ...(!usesMux ? ['max_connections'] : []),
      'status', 'created', 'actions', 'agent', 'destroy',
    ])
    instance.$destroy()
  }
})

test('formatNekoImage compacts long digest-pinned images while preserving full reference', () => {
  const { formatNekoImage } = nekoImageUtils
  assert.deepEqual(plain(formatNekoImage('docker.io/ylangylang/neko-chromium-cdp@sha256:96e413b7a82a0ec6043597151ce5f2183d34188aa81cc692af3365eafa1bd4e2')), {
    name: 'neko-chromium-cdp',
    digest: '@96e413b7',
    short: 'neko-chromium-cdp@96e413b7',
    full: 'docker.io/ylangylang/neko-chromium-cdp@sha256:96e413b7a82a0ec6043597151ce5f2183d34188aa81cc692af3365eafa1bd4e2',
  })
  assert.deepEqual(plain(formatNekoImage(pinnedImage)), {
    name: 'chromium:3.2.0',
    digest: '@270face8',
    short: 'chromium:3.2.0@270face8',
    full: pinnedImage,
  })
  assert.deepEqual(plain(formatNekoImage('m1k1o/neko:chromium')), {
    name: 'neko:chromium',
    digest: '',
    short: 'neko:chromium',
    full: 'm1k1o/neko:chromium',
  })
  assert.deepEqual(plain(formatNekoImage('localhost:5000/org/neko-firefox:dev@sha256:abcdef0123456789')), {
    name: 'neko-firefox:dev',
    digest: '@abcdef01',
    short: 'neko-firefox:dev@abcdef01',
    full: 'localhost:5000/org/neko-firefox:dev@sha256:abcdef0123456789',
  })
  assert.deepEqual(plain(formatNekoImage('sha256:96e413b7a82a0ec6043597151ce5f2183d34188aa81cc692af3365eafa1bd4e2')), {
    name: 'sha256:96e413b7',
    digest: '',
    short: 'sha256:96e413b7',
    full: 'sha256:96e413b7a82a0ec6043597151ce5f2183d34188aa81cc692af3365eafa1bd4e2',
  })
  assert.deepEqual(plain(formatNekoImage('user@host/org/neko:latest')), {
    name: 'neko:latest',
    digest: '',
    short: 'neko:latest',
    full: 'user@host/org/neko:latest',
  })
  assert.deepEqual(plain(formatNekoImage('@sha256:96e413b7a82a0ec6043597151ce5f2183d34188aa81cc692af3365eafa1bd4e2')), {
    name: '@96e413b7',
    digest: '',
    short: '@96e413b7',
    full: '@sha256:96e413b7a82a0ec6043597151ce5f2183d34188aa81cc692af3365eafa1bd4e2',
  })
  assert.deepEqual(plain(formatNekoImage('  ')), { name: '', digest: '', short: '', full: '' })
  assert.deepEqual(plain(formatNekoImage(undefined)), { name: '', digest: '', short: '', full: '' })
})

test('long names, status, and created columns render cleanly without an inline Neko image column', () => {
  const instance = list()
  for (const room of rooms) {
    assert.equal(text(slot(instance, 'name', room)[0]).trim(), room.name)
    assert.equal(text(slot(instance, 'status', room)[0]).trim(), room.status)
    assert.equal(table(instance).data.scopedSlots['item.created']({ item: room })[0].text.trim(), 'relative ' + room.created)
  }
  instance.$destroy()
})

test('profile names use an icon chip below the room title with a full-name tooltip', () => {
  const instance = list()
  const room = { ...rooms[0], profile_id: 'independent-profile', profile_name: 'Long account name '.repeat(8) }
  const [title, tooltip] = elements(slot(instance, 'name', room)[0].children)
  assert.equal(title.data.staticClass, 'room-title')
  assert.equal(text(title), room.name)
  const chip = elements(tooltip.data.scopedSlots.activator({ on: {}, attrs: {} }))[0]
  assert.equal(chip.data.staticClass, 'room-profile')
  assert.equal(chip.data.attrs['aria-label'], 'Browser profile: ' + room.profile_name)
  const [icon, label] = elements(chip.children)
  assert.equal(text(icon), 'mdi-account-circle-outline')
  assert.equal(text(label), room.profile_name)
  assert.equal(text(elements(tooltip.children)[0]), room.profile_name + ' (' + room.profile_id + ')')
  instance.$destroy()
})

test('all five actions preserve room IDs and running, stopped and paused availability', () => {
  const instance = list()
  for (const [item, disabled] of [
    [rooms[0], [true, false, false, false]],
    [rooms[1], [false, true, true, true]],
    [{ ...rooms[1], paused: true }, [false, false, true, true]],
  ]) {
    const controls = elements(slot(instance, 'actions', item)[0].children)
    assert.equal(controls.length, 5)
    assert.deepEqual(plain(controls.slice(0, 4).map(node => node.componentOptions.propsData)),
      ['start', 'stop', 'pause', 'restart'].map((action, index) => ({ action, roomId: item.id, disabled: disabled[index] })))
    const clone = controls[4].data.scopedSlots.activator({ on: {}, attrs: {} })[0]
    assert.equal(clone.data.attrs['aria-label'], 'Clone deployment ' + item.name)
    clone.data.on.click()
    assert.equal(instance.cloneSource, item)
    assert.equal(instance.cloneName, item.name + '-copy')
    assert.equal(slot(instance, 'destroy', item)[0].componentOptions.propsData.action, 'remove')
    assert.equal(slot(instance, 'destroy', item)[0].componentOptions.propsData.roomId, item.id)
  }
  instance.$destroy()
})

test('deployment and Agent still open the selected stable room without changing its data', () => {
  const instance = list()
  for (const item of rooms) {
    const deployment = slot(instance, 'url', item)
    const info = deployment[0].data.scopedSlots.activator({ on: {}, attrs: {} })[0]
    info.data.on.click()
    assert.equal(instance.roomId, item.id)
    assert.equal(instance.dialog, true)
    const link = deployment[1].data.scopedSlots.activator({ on: {}, attrs: {} })[0]
    assert.equal(link.data.attrs.href, item.url)
    assert.equal(link.data.attrs.disabled, !item.running)
    const agent = slot(instance, 'agent', item)[0]
    assert.equal(agent.data.attrs.disabled, false)
    agent.data.on.click()
    assert.equal(instance.agentRoomName, item.name)
    const dialog = elements(instance._render().children).find(node => node.componentOptions?.propsData?.roomName)
    assert.equal(dialog.componentOptions.propsData.roomName, item.name)
    dialog.componentOptions.listeners.close()
    assert.equal(instance.agentRoomName, '')
    assert.equal(item.neko_image, pinnedImage)
  }
  assert.equal(slot(instance, 'agent', { ...rooms[0], name: '' })[0].data.attrs.disabled, true)
  instance.$destroy()
})

function descendants(node) {
  return [node, ...(node.children || []).flatMap(descendants)]
}
function cloneDialog(instance) {
  return elements(instance._render().children).find(node => node.data?.attrs?.['aria-labelledby'] === 'room-clone-title')
}
function prepareClone(instance, name = 'new-room') {
  instance.OpenClone(rooms[0])
  instance.cloneName = name
  instance.$refs.cloneForm = { validate: () => instance.cloneNameRules.every(rule => rule(instance.cloneName) === true) }
}
function deferred() {
  let resolve
  const promise = new Promise(yes => { resolve = yes })
  return { promise, resolve }
}

test('clone dialog contains only the new name and native Enter submit, with autofocus and selection', () => {
  const instance = list()
  prepareClone(instance)
  const dialog = cloneDialog(instance)
  assert.equal(dialog.data.attrs.value, true)
  assert.equal(dialog.data.attrs.persistent, false)
  const nodes = descendants(dialog)
  const fields = nodes.filter(node => node.tag === 'v-text-field')
  assert.equal(fields.length, 1)
  assert.equal(fields[0].data.attrs.label, 'New deployment name')
  assert.equal(fields[0].data.attrs.autofocus, '')
  assert.equal(fields[0].data.attrs.autocomplete, 'off')
  let selected = 0
  fields[0].data.on.focus({ target: { select: () => selected++ } })
  assert.equal(selected, 1)
  assert.equal(nodes.filter(node => node.tag === 'v-form').length, 1)
  assert.equal(typeof nodes.find(node => node.tag === 'v-form').data.on.submit, 'function')
  assert.equal(nodes.find(node => node.tag === 'v-btn' && text(node) === 'Clone and start').data.attrs.type, 'submit')
  assert.doesNotMatch(text(dialog), /password|User password|Neko image|Temporary key/)
  instance.$destroy()
})

test('clone uses shared Add-room syntax rules but requires an explicit valid name', async () => {
  const calls = []
  const instance = list(true, async (...args) => calls.push(args))
  for (const name of ['', 'a', '_room', '.room', '-room', 'bad room', 'room/else', 'room中文']) {
    prepareClone(instance, name)
    await instance.Clone()
    assert.equal(calls.length, 0, name)
    assert.equal(instance.cloneLoading, false)
    assert.ok(instance.cloneNameRules.some(rule => rule(name) !== true))
  }
  for (const name of ['ab', 'room_copy-2.0', 'A1']) {
    assert.ok(instance.cloneNameRules.every(rule => rule(name) === true), name)
  }
  assert.ok(nameRules.roomNameRules.every(rule => rule('') === true), 'Add room retains optional random names')
  const create = compiler.parseComponent(readFileSync(resolve(root, 'src/components/RoomsCreate.vue'), 'utf8'))
  assert.match(create.template.content, /:rules="roomNameRules"/)
  instance.$destroy()
})

test('cancel and dismiss before submission have no API effect or source mutation', () => {
  const calls = [], before = plain(rooms)
  const instance = list(true, async (...args) => calls.push(args))
  for (const close of [() => instance.CloseClone(), () => instance.onCloneDialogInput(false)]) {
    prepareClone(instance)
    instance.cloneError = 'previous failure'
    close()
    assert.equal(instance.cloneSource, null)
    assert.equal(instance.cloneError, '')
    assert.equal(instance.cloneName, '')
  }
  assert.deepEqual(calls, [])
  assert.deepEqual(plain(rooms), before)
  instance.$destroy()
})

test('pending clone blocks repeat submit, Cancel, Escape, backdrop and switching source', async () => {
  const gate = deferred(), calls = []
  const instance = list(true, async (...args) => { calls.push(args); if (args[0] === 'ROOMS_CLONE') return gate.promise })
  prepareClone(instance)
  const pending = instance.Clone()
  assert.equal(instance.cloneLoading, true)
  await instance.Clone()
  instance.CloseClone()
  instance.onCloneDialogInput(false)
  instance.OpenClone(rooms[1])
  assert.equal(instance.cloneSource, rooms[0])
  assert.equal(calls.length, 1)
  const dialog = cloneDialog(instance)
  assert.equal(dialog.data.attrs.persistent, true)
  const controls = descendants(dialog).filter(node => ['v-text-field', 'v-btn'].includes(node.tag))
  assert.equal(controls.length, 3)
  assert.ok(controls.every(node => node.data.attrs.disabled))
  gate.resolve({ id: 'new-id' })
  await pending
  assert.equal(instance.cloneLoading, false)
  assert.equal(instance.cloneSource, null)
  assert.deepEqual(plain(calls), [['ROOMS_CLONE', { roomId: rooms[0].id, name: 'new-room' }], ['ROOMS_LOAD']])
  assert.match(instance.cloneSuccess, /new-room.*created and started/)
  assert.equal(instance.cloneError, '')
  instance.$destroy()
})

test('native form submission dispatches once and retains the same table instance/list selection', async () => {
  const calls = []
  const instance = list(true, async (...args) => { calls.push(args); return { id: 'new-id' } })
  prepareClone(instance, 'new-room-with-Enter')
  const form = descendants(cloneDialog(instance)).find(node => node.tag === 'v-form')
  let prevented = 0
  await form.data.on.submit({ preventDefault: () => prevented++ })
  assert.equal(prevented, 1)
  assert.deepEqual(plain(calls), [['ROOMS_CLONE', { roomId: rooms[0].id, name: 'new-room-with-Enter' }], ['ROOMS_LOAD']])
  assert.equal(instance.rooms, rooms)
  assert.equal(instance.cloneSource, null)
  assert.equal(instance.agentRoomName, '')
  instance.$destroy()
})

test('409 including empty bodies stays inline, preserves exact name and never silently renames', async () => {
  for (const data of ['', {}, { message: 'target storage exists' }, 'name already exists']) {
    const calls = []
    const instance = list(true, async (...args) => {
      calls.push(args)
      throw { isAxiosError: true, response: { status: 409, data } }
    })
    prepareClone(instance, 'existing-name')
    await instance.Clone()
    assert.equal(instance.cloneName, 'existing-name')
    assert.equal(instance.cloneSource, rooms[0])
    assert.equal(instance.cloneLoading, false)
    assert.match(instance.cloneError, /name already exists.*HTTP 409/)
    assert.equal(calls.length, 1)
    assert.equal(instance.cloneSuccess, '')
    const error = descendants(cloneDialog(instance)).find(node => node.tag === 'v-alert')
    assert.equal(error.data.attrs.role, 'alert')
    assert.match(text(error), /HTTP 409/)
    const field = descendants(cloneDialog(instance)).find(node => node.tag === 'v-text-field')
    field.data.on.input('another-name')
    assert.equal(instance.cloneError, '')
    instance.$destroy()
  }
})

test('server and network failures stay inline; lost response is not described as rollback', async () => {
  for (const [error, expected] of [
    [{ isAxiosError: true, response: { status: 400, data: { message: 'unmanaged writable mount' } } }, /HTTP 400.*unmanaged writable mount/],
    [{ isAxiosError: true, response: { status: 500, data: '' } }, /HTTP 500/],
    [new Error('Network Error'), /outcome is unconfirmed.*Refresh the deployment list/],
  ]) {
    const instance = list(true, async () => { throw error })
    prepareClone(instance)
    await instance.Clone()
    assert.match(instance.cloneError, expected)
    assert.equal(instance.cloneLoading, false)
    assert.equal(instance.cloneSource, rooms[0])
    assert.equal(instance.cloneSuccess, '')
    instance.$destroy()
  }
})

test('refresh failure after creation keeps committed success, without offering another POST', async () => {
  const calls = []
  const instance = list(true, async (...args) => {
    calls.push(args)
    if (args[0] === 'ROOMS_LOAD') throw new Error('refresh failed')
    return { id: 'committed-room' }
  })
  prepareClone(instance)
  await instance.Clone()
  assert.equal(instance.cloneSource, null)
  assert.equal(instance.cloneLoading, false)
  assert.equal(instance.cloneError, '')
  assert.match(instance.cloneSuccess, /created and started/)
  assert.match(instance.cloneRefreshError, /created.*refresh failed.*do not clone again/)
  await instance.Clone()
  assert.equal(calls.length, 2)
  instance.$destroy()
})

test('optional connections use compact desktop actions without shrinking targets or changing mux/mobile layout', () => {
  for (const usesMux of [true, false]) {
    const instance = list(usesMux)
    assert.equal(slot(instance, 'actions')[0].data.class['room-actions--compact'], !usesMux)
    instance.$destroy()
  }
  assert.match(source.styles[0].content, /@media \(min-width: 600px\)\s*\{[\s\S]*\.room-actions--compact\s*\{[^}]*grid-template-columns: repeat\(3, 36px\);[^}]*width: max-content;/)
})

test('layout rules are scoped, drop unused image-column styles, and leave mux action buttons on one line', () => {
  assert.deepEqual(compiler.compile(source.template.content).errors, [])
  assert.equal(source.styles.length, 1)
  assert.equal(source.styles[0].scoped, true)
  const style = source.styles[0].content
  assert.match(style, /\.room-name\s*\{[^}]*min-width:[^}]*overflow-wrap: anywhere/s)
  assert.doesNotMatch(style, /\.room-image\b/)
  assert.match(style, /\.room-actions\s*\{[^}]*white-space: nowrap/s)
  assert.doesNotMatch(style, /table-layout:\s*fixed/)
  assert.doesNotMatch(style.match(/\.room-name\s*\{([^}]*)\}/)[1], /overflow:\s*hidden/)
  assert.match(style, /\.room-profile-name\s*\{[^}]*overflow: hidden;[^}]*text-overflow: ellipsis;[^}]*white-space: nowrap/s)
  const codeRule = style.match(/\.room-user-code\s*\{([^}]*)\}/)[1]
  assert.match(codeRule, /white-space:\s*normal/)
  assert.match(codeRule, /overflow-wrap:\s*anywhere/)
  assert.match(codeRule, /height:\s*auto/)
  assert.match(codeRule, /max-width:\s*100%/)
  assert.doesNotMatch(codeRule, /white-space:\s*nowrap/)
})

const settle = () => new Promise(resolve => setImmediate(resolve))

test('RoomsList polls global pending requests and active keys, attaches sub-rows under each room, supports inline approve/deny/PATCH/revoke, and pauses on 401', async () => {
  const pendingA = {
    request_id: 'req-a',
    user_code: 'amber-cedar-river-stone-tiger',
    room_name: rooms[0].name,
    label: 'claude: check inbox',
    requested_ttl_seconds: 28800,
    requested_sliding: true,
    created_at: '2026-12-10T05:00:00Z',
    expires_at: '2026-12-10T05:10:00Z',
  }
  const ghostProbe = {
    request_id: 'req-ghost',
    user_code: 'coral-maple-otter-pearl-zebra',
    room_name: 'nonexistent-probe-room',
    label: 'attacker probe',
    requested_ttl_seconds: 3600,
    requested_sliding: false,
    created_at: '2026-12-10T05:01:00Z',
    expires_at: '2026-12-10T05:11:00Z',
  }
  const activeKeyA = {
    key_id: 'key-a',
    room_name: rooms[0].name,
    label: 'codex: browse docs',
    created_at: '2026-12-10T04:00:00Z',
    expires_at: '2026-12-10T06:00:00Z',
    ttl_seconds: 3600,
    sliding: false,
    active_connections: 1,
    access_count: 14,
    last_used_at: '2026-12-10T05:02:00Z',
  }

  const intervals = []
  const cleared = []
  const approveCalls = []
  const denyCalls = []
  const patchCalls = []
  const revokeCalls = []
  let requestsPayload = [pendingA, ghostProbe]
  let keysPayload = [activeKeyA]

  const Component = loadRoomsListComponent({
    listAllAgentRequests: async () => requestsPayload.map(x => ({ ...x })),
    listAllAgentKeys: async () => keysPayload.map(x => ({ ...x })),
    approveAgentRequest: async (...args) => { approveCalls.push(args); return { ...activeKeyA } },
    denyAgentRequest: async (...args) => { denyCalls.push(args) },
    updateAgentKey: async (room, keyId, payload) => {
      patchCalls.push([room, keyId, payload])
      return { ...activeKeyA, ...payload }
    },
    revokeAgentKey: async (...args) => { revokeCalls.push(args) },
  }, {
    setInterval: (fn, ms) => { const id = { fn, ms }; intervals.push(id); return id },
    clearInterval: id => { cleared.push(id) },
  })

  const instance = new Component({
    ...compiled,
    beforeCreate() { this.$store = { state: { rooms, roomsConfig: { uses_mux: true } }, dispatch: async () => ({}) } },
  })
  instance.$mount()
  await settle()

  assert.equal(intervals.length, 1)
  assert.equal(intervals[0].ms, 2500)

  // Ghost probe for nonexistent room is hidden from visiblePendingRequests banner
  assert.deepEqual(plain(instance.visiblePendingRequests.map(r => r.request_id)), ['req-a'])
  assert.deepEqual(plain(instance.expandedRooms.map(r => r.name)), [rooms[0].name])
  assert.equal(instance.pendingCountForRoom(rooms[0].name), 1)
  assert.equal(instance.pendingCountForRoom(rooms[1].name), 0)
  assert.equal(instance.activeKeyCountForRoom(rooms[0].name), 1)

  // Rendered tree has top pending banner AND attached expanded-item sub-row for rooms[0]
  const rendered = elements(instance._render().children)
  const banner = rendered.find(node => node.data?.staticClass?.includes('pending-agent-banner'))
  assert.ok(banner, 'expected top pending alert banner')
  assert.match(text(banner), /claude: check inbox/)
  assert.match(text(banner), /amber-cedar-river-stone-tiger/)
  assert.doesNotMatch(text(banner), /attacker probe/)

  const dataTable = rendered.find(node => node.tag === 'v-data-table')
  assert.equal(dataTable.data.attrs['item-key'], 'id')
  assert.deepEqual(plain(dataTable.data.attrs.expanded.map(r => r.id)), [rooms[0].id])
  const expanded = elements(dataTable.data.scopedSlots['expanded-item']({ headers: instance.headers, item: rooms[0] }))[0]
  const expandedText = text(expanded)
  assert.match(expandedText, /claude: check inbox/)
  assert.match(expandedText, /amber-cedar-river-stone-tiger/)
  assert.match(expandedText, /codex: browse docs/)
  assert.match(expandedText, /14 accesses/)
  assert.match(expandedText, /1 connection/)
  // Pending appears before Active keys in the attached sub-row
  assert.ok(expandedText.indexOf('claude: check inbox') < expandedText.indexOf('codex: browse docs'))

  // Room row Agent button is highlighted warning when pending requests exist
  const agentBtn = elements(dataTable.data.scopedSlots['item.agent']({ item: rooms[0] }))[0]
  assert.equal(agentBtn.data.attrs.color, 'warning')
  assert.equal(agentBtn.data.attrs.outlined, false)

  // Inline Approve uses Agent's requested TTL + sliding and optimistically shows the issued key
  const approvedKey = {
    ...activeKeyA,
    key_id: 'key-approved',
    label: 'claude: check inbox',
    ttl_seconds: 28800,
    sliding: true,
  }
  requestsPayload = []
  keysPayload = [activeKeyA, approvedKey]
  await instance.ApprovePendingRequest(pendingA)
  await settle()
  assert.deepEqual(plain(approveCalls), [[rooms[0].name, 'req-a', { ttl_seconds: 28800, sliding: true }]])
  assert.equal(instance.pendingCountForRoom(rooms[0].name), 0)
  assert.ok(instance.activeKeysForRoom(rooms[0].name).some(k => k.key_id === 'key-approved'))

  // Inline PATCH updates key TTL/sliding in place
  await instance.UpdateAgentKey(activeKeyA, { ttl_seconds: 86400, sliding: true })
  assert.deepEqual(plain(patchCalls), [[rooms[0].name, 'key-a', { ttl_seconds: 86400, sliding: true }]])
  assert.equal(instance.activeAgentKeys[0].ttl_seconds, 86400)
  assert.equal(instance.activeAgentKeys[0].sliding, true)

  // Inline Deny and Revoke call the right room endpoints
  await instance.DenyPendingRequest({ ...pendingA, request_id: 'req-deny' })
  assert.deepEqual(plain(denyCalls), [[rooms[0].name, 'req-deny']])

  keysPayload = []
  await instance.RevokeAgentKey(activeKeyA)
  await settle()
  assert.deepEqual(plain(revokeCalls), [[rooms[0].name, 'key-a']])
  assert.deepEqual(plain(instance.expandedRooms), [])
  const afterRevokeRendered = elements(instance._render().children)
  const emptyBar = afterRevokeRendered.find(node => node.data?.staticClass?.includes('agent-keys-empty-bar'))
  assert.ok(emptyBar, 'expected Active Agent keys (0) status bar when no active keys remain')
  assert.match(text(emptyBar), /Active Agent keys \(0\)/)
  assert.match(text(emptyBar), /persist across Manager restarts until expired or revoked/)

  // Destroy cleans up polling timer
  instance.$destroy()
  assert.deepEqual(cleared, [intervals[0]])

  // 401 pauses polling and clears interval
  const authCleared = []
  const authIntervals = []
  let pollHits = 0
  const UnauthComponent = loadRoomsListComponent({
    listAllAgentRequests: async () => { pollHits++; throw { isAxiosError: true, response: { status: 401 } } },
    listAllAgentKeys: async () => [],
  }, {
    setInterval: (fn, ms) => { const id = { fn, ms }; authIntervals.push(id); return id },
    clearInterval: id => { authCleared.push(id) },
  })
  const unauth = new UnauthComponent({
    ...compiled,
    beforeCreate() { this.$store = { state: { rooms, roomsConfig: { uses_mux: true } }, dispatch: async () => ({}) } },
  })
  unauth.$mount()
  await settle()
  assert.equal(pollHits, 1)
  assert.deepEqual(authCleared, [authIntervals[0]])
  await unauth.LoadAgentOverview(true)
  assert.equal(pollHits, 1)
  unauth.$destroy()
})

test('RoomsList deep-link ?agent=<roomName> auto-opens AgentAccess once when room is loaded', async () => {
  const Component = loadRoomsListComponent({}, {
    window: { location: { search: '?agent=' + encodeURIComponent(rooms[1].name) } },
    setInterval: () => ({}),
    clearInterval: () => undefined,
  })
  const state = Vue.observable({ rooms: [], roomsConfig: { uses_mux: true } })
  const instance = new Component({
    ...compiled,
    beforeCreate() { this.$store = { state, dispatch: async () => ({}) } },
  })
  instance.$mount()
  assert.equal(instance.agentRoomName, '')

  // Once rooms finish loading, ?agent=<name> opens the matching room dialog automatically
  state.rooms = rooms
  await settle()
  assert.equal(instance.agentRoomName, rooms[1].name)

  // Closing the dialog does not re-open it when rooms refresh again
  instance.onAgentDialogClose()
  assert.equal(instance.agentRoomName, '')
  state.rooms = [...rooms]
  await settle()
  assert.equal(instance.agentRoomName, '')
  instance.$destroy()
})

test('RoomInfo shows Neko image, outdated warning tooltip, Recreate button, and handles post-recreate container ID change safely', async () => {
  const infoPath = resolve(root, 'src/components/RoomInfo.vue')
  const infoSfc = compiler.parseComponent(readFileSync(infoPath, 'utf8'))
  assert.deepEqual(compiler.compile(infoSfc.template.content).errors, [])
  const infoCompiled = compiler.compileToFunctions(infoSfc.template.content)

  const actionBtnPath = resolve(root, 'src/components/RoomActionBtn.vue')
  const actionBtnSfc = compiler.parseComponent(readFileSync(actionBtnPath, 'utf8'))
  const actionBtnExports = {}
  runInNewContext(ts.transpileModule(actionBtnSfc.script.content, {
    compilerOptions: { ...options, module: ts.ModuleKind.CommonJS }, fileName: actionBtnPath,
  }).outputText, {
    exports: actionBtnExports,
    require: createRequire(actionBtnPath),
  }, { filename: actionBtnPath })
  const RoomActionBtn = actionBtnExports.default

  const infoExports = {}
  const infoMocks = {
    './RoomLink.vue': Vue.extend({ props: ['roomId', 'room', 'password', 'username', 'label'] }),
    './RoomActionBtn.vue': action,
    '@/utils/neko-image': nekoImageUtils,
    '@/api/index': {},
  }
  runInNewContext(ts.transpileModule(infoSfc.script.content, {
    compilerOptions: { ...options, module: ts.ModuleKind.CommonJS }, fileName: infoPath,
  }).outputText, {
    exports: infoExports,
    require: name => infoMocks[name] || createRequire(infoPath)(name),
  }, { filename: infoPath })
  const RoomInfo = infoExports.default

  Vue.filter('nanocpus', v => String(v))
  Vue.filter('memory', v => String(v))

  const outdatedRoom = { ...rooms[0], id: 'old-room-id', is_outdated: true, running: true, status: 'Up 5 minutes' }
  const recreatedRoom = { ...rooms[0], id: 'new-room-id', is_outdated: false, running: true, status: 'Up 1 second' }
  const storeState = Vue.observable({
    rooms: [outdatedRoom],
    roomsConfig: { uses_mux: true },
    browserPolicyExtensions: [],
  })
  const dispatches = []
  const settingsFixture = {
    name: outdatedRoom.name,
    neko_image: pinnedImage,
    user_pass: 'u',
    admin_pass: 'a',
    max_connections: 0,
    control_protection: false,
    implicit_control: true,
    screen: '1920x1080@30',
    video_codec: 'vp8',
    video_bitrate: 3072,
    video_pipeline: '',
    video_max_fps: 30,
    audio_codec: 'opus',
    audio_bitrate: 128,
    audio_pipeline: '',
    broadcast_pipeline: '',
    envs: {},
    labels: {},
    mounts: [],
    resources: { nano_cpus: 0, memory: 0, cpu_shares: 0, shm_size: 2147483648, gpus: [], devices: [] },
    hostname: 'neko',
    dns: null,
    browser_policy: null,
  }
  const dispatch = async (type, payload) => {
    dispatches.push([type, payload])
    if (type === 'ROOMS_SETTINGS') return { ...settingsFixture }
    if (type === 'ROOMS_STATS') return { connections: 0, host: '', members: [] }
    if (type === 'ROOMS_RECREATE') {
      storeState.rooms = [recreatedRoom]
      return recreatedRoom
    }
    return undefined
  }

  const emittedRecreated = []
  const emittedClose = []
  const info = new RoomInfo({
    ...infoCompiled,
    propsData: { roomId: 'old-room-id' },
    beforeCreate() {
      this.$store = { state: storeState, dispatch }
      this.$swal = async () => ({ isConfirmed: true })
    },
  })
  info.$on('recreated', id => emittedRecreated.push(id))
  info.$on('close', () => emittedClose.push(true))
  await settle()

  const walkInfo = node => {
    if (!node) return []
    const children = [...(node.children || [])]
    if (node.tag === 'v-simple-table' && node.data?.scopedSlots?.default) {
      children.push(...(node.data.scopedSlots.default() || []))
    }
    return [node, ...children.flatMap(walkInfo)]
  }
  const findImageRow = vnode => walkInfo(vnode).find(node => node.data?.staticClass?.includes('room-info-image'))

  // Outdated room renders compact image text with full title, warning mdi-update icon with tooltip, and Recreate RoomActionBtn
  const initialVnode = info._render()
  const imageRow = findImageRow(initialVnode)
  assert.ok(imageRow, 'expected .room-info-image container inside RoomInfo')
  assert.match(text(imageRow), /chromium:3\.2\.0@270face8/)
  const imageNameSpan = descendants(imageRow).find(node => node.data?.staticClass?.includes('room-info-image-name'))
  assert.equal(imageNameSpan.data.attrs.title, pinnedImage)
  const outdatedTooltip = descendants(imageRow).find(node => node.tag === 'v-tooltip')
  assert.ok(outdatedTooltip, 'expected outdated warning tooltip when room.is_outdated is true')
  assert.equal(text(elements(outdatedTooltip.children)[0]).trim(), 'This image is outdated. Recreate room to update it.')
  const warningIcon = elements(outdatedTooltip.data.scopedSlots.activator({ on: {}, attrs: {} }))[0]
  assert.equal(warningIcon.data.attrs.color, 'warning')
  assert.equal(text(warningIcon).trim(), 'mdi-update')
  const recreateBtn = descendants(imageRow).find(node => node.componentOptions?.propsData?.action === 'recreate')
  assert.ok(recreateBtn, 'expected RoomActionBtn action="recreate" inside RoomInfo')
  assert.equal(recreateBtn.componentOptions.propsData.roomId, 'old-room-id')
  assert.equal(recreateBtn.componentOptions.propsData.disabled, false)

  // Technical details is collapsed by default and reveals full image when expanded
  assert.equal(info.technicalPanel, null)
  assert.equal(info.technicalDetailsOpen, false)
  assert.doesNotMatch(text(initialVnode), new RegExp(pinnedImage.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')))
  info.technicalPanel = 0
  const expandedVnode = info._render()
  const expandedAllText = walkInfo(expandedVnode).map(n => n.text || '').join(' ')
  assert.match(expandedAllText, new RegExp(pinnedImage.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')))
  info.technicalPanel = null

  // Simulate clicking Recreate via real RoomActionBtn: ROOMS_RECREATE removes old ID and adds new ID
  const statsCallsBefore = dispatches.filter(([t]) => t === 'ROOMS_STATS').length
  const btn = new RoomActionBtn({
    propsData: { action: 'recreate', roomId: 'old-room-id' },
    beforeCreate() {
      this.$store = { state: storeState, dispatch }
      this.$swal = async () => ({ isConfirmed: true })
    },
  })
  const btnDone = []
  btn.$on('done', payload => { btnDone.push(payload); info.onRecreated(payload) })
  await btn.Action()
  await settle()

  // While roomId is still old-room-id (old room deleted from store), RoomInfo renders safely without throwing or calling ROOMS_STATS
  assert.equal(info.room, undefined)
  assert.equal(dispatches.filter(([t]) => t === 'ROOMS_STATS').length, statsCallsBefore)
  const missingRoomVnode = info._render()
  const missingRow = findImageRow(missingRoomVnode)
  assert.equal(descendants(missingRow).find(node => node.tag === 'v-tooltip'), undefined)
  assert.equal(descendants(missingRow).find(node => node.componentOptions?.propsData?.action === 'recreate').componentOptions.propsData.disabled, true)

  // RoomActionBtn emitted done with recreated room and RoomInfo emitted recreated with new ID
  assert.equal(btnDone.length, 1)
  assert.equal(btnDone[0].id, 'new-room-id')
  assert.deepEqual(emittedRecreated, ['new-room-id'])
  assert.deepEqual(emittedClose, [])

  // Without a new room ID, RoomInfo emits close cleanly
  info.onRecreated(undefined)
  assert.deepEqual(emittedClose, [true])

  // RoomsList updates roomId on recreated and closes dialog when no ID is returned
  const listInst = list()
  listInst.roomId = 'old-room-id'
  listInst.dialog = true
  listInst.onRoomRecreated('new-room-id')
  assert.equal(listInst.roomId, 'new-room-id')
  assert.equal(listInst.dialog, true)
  listInst.onRoomRecreated(undefined)
  assert.equal(listInst.dialog, false)

  // Fresh (non-outdated) room hides the warning icon
  storeState.rooms = [recreatedRoom]
  const freshInfo = new RoomInfo({
    ...infoCompiled,
    propsData: { roomId: 'new-room-id' },
    beforeCreate() {
      this.$store = { state: storeState, dispatch }
      this.$swal = async () => ({ isConfirmed: true })
    },
  })
  await settle()
  const freshRow = findImageRow(freshInfo._render())
  assert.equal(descendants(freshRow).find(node => node.tag === 'v-tooltip'), undefined)
  assert.equal(descendants(freshRow).find(node => node.componentOptions?.propsData?.action === 'recreate').componentOptions.propsData.disabled, false)

  btn.$destroy()
  info.$destroy()
  freshInfo.$destroy()
  listInst.$destroy()
})

test('RoomInfo hides empty/zero fields and sections, fixes Display name, and omits circular member gauge', async () => {
  const infoPath = resolve(root, 'src/components/RoomInfo.vue')
  const infoSfc = compiler.parseComponent(readFileSync(infoPath, 'utf8'))
  const infoCompiled = compiler.compileToFunctions(infoSfc.template.content)
  const infoExports = {}
  const infoMocks = {
    './RoomLink.vue': Vue.extend({ props: ['roomId', 'room', 'password', 'username', 'label'] }),
    './RoomActionBtn.vue': action,
    '@/utils/neko-image': nekoImageUtils,
    '@/api/index': {},
  }
  runInNewContext(ts.transpileModule(infoSfc.script.content, {
    compilerOptions: { ...options, module: ts.ModuleKind.CommonJS }, fileName: infoPath,
  }).outputText, {
    exports: infoExports,
    require: name => infoMocks[name] || createRequire(infoPath)(name),
  }, { filename: infoPath })
  const RoomInfo = infoExports.default

  const storeState = Vue.observable({
    rooms: [{ ...rooms[0], id: 'sparse-id', name: 'yahaha', running: true, status: 'Up 2 days' }],
    roomsConfig: { uses_mux: true },
    browserPolicyExtensions: [],
  })
  const sparseSettings = {
    name: 'yahaha',
    profile_id: 'prof-123',
    profile_name: 'yahaha-profile',
    neko_image: pinnedImage,
    user_pass: 'u-secret',
    admin_pass: 'a-secret',
    max_connections: 0,
    control_protection: false,
    implicit_control: true,
    screen: '1920x1080@30',
    video_codec: 'VP8',
    video_bitrate: 0,
    video_pipeline: '',
    video_max_fps: 0,
    audio_codec: 'OPUS',
    audio_bitrate: 0,
    audio_pipeline: '',
    broadcast_pipeline: '',
    envs: {},
    labels: {},
    mounts: [],
    resources: { nano_cpus: 0, memory: 0, cpu_shares: 0, shm_size: 0, gpus: [], devices: [] },
    hostname: '',
    dns: [],
    browser_policy: null,
  }
  const info = new RoomInfo({
    ...infoCompiled,
    propsData: { roomId: 'sparse-id' },
    beforeCreate() {
      this.$store = {
        state: storeState,
        dispatch: async type => {
          if (type === 'ROOMS_SETTINGS') return { ...sparseSettings }
          if (type === 'ROOMS_STATS') {
            return {
              connections: 2,
              host: 'm1',
              members: [
                { id: 'm1', displayname: 'admin', admin: true, muted: false },
                { id: 'm2', displayname: 'll', admin: false, muted: true },
              ],
            }
          }
          return undefined
        },
      }
    },
  })
  await settle()

  const walkInfo = node => {
    if (!node) return []
    const children = [...(node.children || [])]
    if (node.tag === 'v-simple-table' && node.data?.scopedSlots?.default) {
      children.push(...(node.data.scopedSlots.default() || []))
    }
    return [node, ...children.flatMap(walkInfo)]
  }

  // Collapsed by default: shows Access, Essentials, Online members with fixed Display name, no donut chart
  const collapsedNodes = walkInfo(info._render())
  const collapsedText = collapsedNodes.map(n => n.text || '').join(' ')
  const roomLinks = collapsedNodes.filter(n => n.componentOptions?.propsData && 'password' in n.componentOptions.propsData)
  assert.deepEqual(
    plain(roomLinks.map(n => ({ username: n.componentOptions.propsData.username, password: n.componentOptions.propsData.password }))),
    [
      { username: 'user', password: 'u-secret' },
      { username: 'admin', password: 'a-secret' },
    ],
  )
  assert.equal(collapsedNodes.filter(n => n.tag === 'v-progress-circular').length, 0)
  assert.match(collapsedText, /Display name/)
  assert.doesNotMatch(collapsedText, /Dispaly name/)
  assert.match(collapsedText, /yahaha-profile/)
  assert.doesNotMatch(collapsedText, /Retained after deployment removal/)
  assert.doesNotMatch(collapsedText, /prof-123/)
  assert.match(collapsedText, /admin/)
  assert.match(collapsedText, /ll/)

  // Expanded Technical details hides all empty/zero fields and empty sections
  info.technicalPanel = 0
  const expandedText = walkInfo(info._render()).map(n => n.text || '').join(' ')
  assert.match(expandedText, /prof-123/)
  assert.match(expandedText, /Video codec/)
  assert.match(expandedText, /Audio codec/)
  assert.doesNotMatch(expandedText, /Video bitrate|Video pipeline|Video max FPS|Audio bitrate|Audio pipeline|Broadcast pipeline/)
  assert.doesNotMatch(expandedText, /Environment variables|Labels|Mounts|Resources|Network|Browser policy/)
  assert.doesNotMatch(expandedText, /--undefined--|--not used--|--none--|--system-default--/)

  info.$destroy()
})

test('RoomLink copies bare password and invite URL separately via clipboard helper', async () => {
  const linkPath = resolve(root, 'src/components/RoomLink.vue')
  const linkSfc = compiler.parseComponent(readFileSync(linkPath, 'utf8'))
  assert.deepEqual(compiler.compile(linkSfc.template.content).errors, [])
  const linkCompiled = compiler.compileToFunctions(linkSfc.template.content)
  const copiedValues = []
  const linkExports = {}
  const timeouts = []
  runInNewContext(ts.transpileModule(linkSfc.script.content, {
    compilerOptions: { ...options, module: ts.ModuleKind.CommonJS }, fileName: linkPath,
  }).outputText, {
    exports: linkExports,
    window: {
      setTimeout: fn => { timeouts.push(fn); return timeouts.length },
      clearTimeout: () => undefined,
    },
    HTMLElement: class HTMLElement {},
    require: name => {
      if (name === '@/utils/clipboard') return { copyText: async val => { copiedValues.push(val); return true } }
      if (name === '@/api/index') return {}
      return createRequire(linkPath)(name)
    },
  }, { filename: linkPath })

  const RoomLink = linkExports.default
  const instance = new RoomLink({
    ...linkCompiled,
    propsData: {
      room: { id: 'r1', name: 'yahaha', url: 'https://neko.local/rooms/yahaha/', running: true },
      password: 'p@ss word+1',
      label: 'Open room',
    },
  })

  // Masked by default
  const initialField = descendants(instance._render()).find(n => n.tag === 'v-text-field')
  assert.equal(initialField.data.attrs.value, '••••••••')

  // Copy password copies bare password only
  assert.equal(await instance.copyPassword(), true)
  assert.equal(instance.copiedKind, 'password')
  assert.equal(copiedValues[0], 'p@ss word+1')

  // Copy invite link copies full room.url + encoded ?pwd= when username is omitted
  assert.equal(await instance.copyInviteLink(), true)
  assert.equal(instance.copiedKind, 'link')
  assert.equal(copiedValues[1], 'https://neko.local/rooms/yahaha/?pwd=p%40ss%20word%2B1')

  // Timeout clears feedback cleanly
  timeouts[timeouts.length - 1]()
  assert.equal(instance.copiedKind, '')
  instance.$destroy()

  // With username="user" and username="admin", invite URL includes ?usr=...&pwd=... to skip Neko name prompt
  for (const role of ['user', 'admin']) {
    const roleCopied = []
    const roleInst = new RoomLink({
      ...linkCompiled,
      propsData: {
        room: { id: 'r1', name: 'yahaha', url: 'https://neko.local/room/yahaha/', running: true },
        password: 'p@ss word+1',
        username: role,
        label: 'Open room',
      },
    })
    const expectedURL = `https://neko.local/room/yahaha/?usr=${role}&pwd=p%40ss%20word%2B1`
    assert.equal(roleInst.url, expectedURL)
    const beforeLen = copiedValues.length
    assert.equal(await roleInst.copyInviteLink(), true)
    roleCopied.push(copiedValues[beforeLen])
    assert.deepEqual(roleCopied, [expectedURL])
    const openBtn = descendants(roleInst._render()).find(n => n.tag === 'v-tooltip' && n.data?.scopedSlots?.activator && descendants(n.data.scopedSlots.activator({ on: {}, attrs: {} })[0]).some(c => c.data?.attrs?.['data-action'] === 'open-room'))
    const openActivator = openBtn.data.scopedSlots.activator({ on: {}, attrs: {} })[0]
    assert.equal(openActivator.data.attrs.href, expectedURL)
    roleInst.$destroy()
  }
})

test('RoomsCreate collapses secondary/advanced panels by default and hides single-image selector from top basics', () => {
  const createPath = resolve(root, 'src/components/RoomsCreate.vue')
  const createSfc = compiler.parseComponent(readFileSync(createPath, 'utf8'))
  assert.deepEqual(compiler.compile(createSfc.template.content).errors, [])
  const createExports = {}
  const enums = {
    BrowserPolicyTypeEnum: { chromium: 'chromium', firefox: 'firefox' },
    RoomMountTypeEnum: { private: 'private', public: 'public' },
  }
  runInNewContext(ts.transpileModule(createSfc.script.content, {
    compilerOptions: { ...options, module: ts.ModuleKind.CommonJS }, fileName: createPath,
  }).outputText, {
    exports: createExports,
    require: name => {
      if (name === '@/api/index') return enums
      if (name === '@/utils/random') return { randomPassword: () => 'randpass' }
      if (name === '@/utils/room-name') return nameRules
      if (name === '@/utils/neko-image') return nekoImageUtils
      return createRequire(createPath)(name)
    },
  }, { filename: createPath })

  const RoomsCreate = createExports.default
  const state = {
    roomsConfig: { neko_images: [pinnedImage], storage_enabled: true, uses_mux: true },
    profiles: [],
    defaultRoomSettings: {
      name: '', profile_id: '', profile_name: '', clone_profile: false, neko_image: '',
      max_connections: 10, user_pass: '', admin_pass: '', control_protection: false, implicit_control: false,
      screen: '1920x1080@30', video_codec: 'VP8', video_bitrate: 3072, video_pipeline: '', video_max_fps: 25,
      audio_codec: 'OPUS', audio_bitrate: 128, audio_pipeline: '', broadcast_pipeline: '',
      envs: {}, mounts: [], resources: { nano_cpus: 0, memory: 0, shm_size: 2147483648, devices: [] },
      hostname: '', dns: [],
    },
    defaultBrowserPolicyContent: { extensions: [], developer_tools: true, persistent_data: true },
    browserPolicyConfig: [],
    browserPolicyExtensions: [],
    videoCodecs: ['VP8'],
    audioCodecs: ['OPUS'],
    availableScreens: ['1920x1080@30'],
  }

  const single = new RoomsCreate({ beforeCreate() { this.$store = { state } } })
  assert.deepEqual(plain(single.openPanels), [])
  assert.equal(single.showTopImageSelect, false)
  single.$destroy()

  state.roomsConfig.neko_images = [pinnedImage, 'm1k1o/neko:firefox']
  const multi = new RoomsCreate({ beforeCreate() { this.$store = { state } } })
  assert.equal(multi.showTopImageSelect, true)
  multi.$destroy()
})
