const assert = require('node:assert/strict')
const { readFileSync } = require('node:fs')
const { createRequire } = require('node:module')
const { resolve } = require('node:path')
const { test } = require('node:test')
const { runInNewContext } = require('node:vm')
const ts = require('typescript')
const compiler = require('vue-template-compiler')

const root = resolve(__dirname, '..')
const config = ts.readConfigFile(resolve(root, 'tsconfig.json'), ts.sys.readFile).config
const options = ts.convertCompilerOptionsFromJson(config.compilerOptions, root).options

// Exercise the actual TypeScript and Vue class methods using existing compiler dependencies.
// No browser/test-framework dependency is needed; real clipboard paste is a browser acceptance check.
function load(file, mocks = {}, globals = {}) {
  const filename = resolve(root, file)
  const source = readFileSync(filename, 'utf8')
  const code = file.endsWith('.vue') ? compiler.parseComponent(source).script.content : source
  const output = ts.transpileModule(code, {
    compilerOptions: { ...options, module: ts.ModuleKind.CommonJS },
    fileName: filename,
  }).outputText
  const exports = {}
  const localRequire = createRequire(filename)
  runInNewContext(output, {
    exports, Error, console, setInterval, clearInterval,
    require: name => Object.prototype.hasOwnProperty.call(mocks, name) ? mocks[name] : localRequire(name),
    ...globals,
  }, { filename })
  return exports
}

const plain = value => JSON.parse(JSON.stringify(value))
// VM/host promises cross realms; drain their microtasks before checking non-blocking copy feedback.
const settle = () => new Promise(setImmediate)
function deferred() {
  let resolve, reject
  const promise = new Promise((yes, no) => { resolve = yes; reject = no })
  return { promise, resolve, reject }
}
function textarea(value = 'canonical\nprompt') {
  const calls = []
  return {
    value, calls,
    focus: () => calls.push('focus'),
    select: () => calls.push('select'),
    setSelectionRange: (start, end) => calls.push([start, end]),
  }
}

const promptResponse = {
  room_name: 'stable-room',
  request_url: 'http://manager.test/rooms/stable-room/agent/requests',
  prompt: 'Connect to my Neko browser room "stable-room" (no key in chat):\n1. Run: curl -sS -X POST http://manager.test/rooms/stable-room/agent/requests -H \'Content-Type: application/json\' -d \'{"label":"<your-name>"}\'\n2. Send me ONLY the user_code to approve in Neko (never share poll_token or bearer token), then follow the returned instructions.',
}
const pendingRequest = {
  request_id: 'req-1234',
  user_code: 'amber-cedar-river-stone-tiger',
  room_name: 'stable-room',
  label: 'claude-code',
  requested_ttl_seconds: 28800,
  requested_sliding: true,
  created_at: '2026-01-01T00:00:00Z',
  expires_at: '2026-01-01T00:10:00Z',
}
const metadata = {
  key_id: 'key-5678', room_name: 'stable-room', label: 'claude-code',
  created_at: '2026-01-01T00:00:10Z', expires_at: '2026-01-01T01:00:10Z',
  ttl_seconds: 3600, sliding: false, active_connections: 2,
  access_count: 5, last_used_at: '2026-01-01T00:05:00Z',
}
function dialog(overrides = {}, copy = async () => true, timers = {}) {
  const service = {
    getAgentPrompt: async () => ({ ...promptResponse }),
    listAgentRequests: async () => [],
    approveAgentRequest: async () => ({ ...metadata }),
    denyAgentRequest: async () => undefined,
    listAgentKeys: async () => [],
    updateAgentKey: async (_room, _keyId, payload) => ({ ...metadata, ...payload }),
    revokeAgentKey: async () => undefined,
    agentErrorMessage: error => error.message,
    ...overrides,
  }
  const Component = load('src/components/AgentAccess.vue', {
    '@/api/agent': service, '@/utils/clipboard': { copyPrompt: copy },
  }, timers).default
  const instance = new Component({ propsData: { roomName: 'stable-room' } })
  instance.$refs.prompt = textarea(promptResponse.prompt)
  return instance
}

test('API uses management pathname, encoded stable names, Device Approval routes and no legacy createAgentKey', async () => {
  for (const pathname of ['/manage/', '/prefix/manage///', '/']) {
    const calls = []
    const defaults = { headers: { sentinel: 'unchanged' } }
    const mock = {
      defaults,
      create: options => {
        assert.deepEqual(plain(options), { timeout: 15000 })
        return Object.fromEntries(['get', 'post', 'patch', 'delete'].map(method => [method, async (...args) => {
          calls.push([method, ...args])
          const url = args[0]
          if (method === 'get' && url.endsWith('/prompt')) return { data: promptResponse }
          if (method === 'get' && url.endsWith('/requests')) return { data: { requests: [pendingRequest] } }
          if (method === 'post' && url.endsWith('/approve')) return { data: metadata }
          if (method === 'post' && url.endsWith('/deny')) return { data: undefined }
          if (method === 'get' && url.endsWith('/keys')) return { data: { keys: [metadata] } }
          if (method === 'patch' && url.includes('/keys/')) return { data: { ...metadata, ...args[1] } }
          return { data: undefined }
        }]))
      },
    }
    let interceptorInstalls = 0
    const api = load('src/api/agent.ts', { axios: mock, '@/auth': {
      managerBasePath: 'http://manager.test' + pathname.replace(/\/+$/, ''),
      installManagerAuthInterceptor: () => { interceptorInstalls++ },
    } })
    assert.equal(interceptorInstalls, 1)
    assert.equal(api.createAgentKey, undefined)
    assert.deepEqual(await api.listAllAgentRequests(), [pendingRequest])
    assert.deepEqual(await api.listAllAgentKeys(), [metadata])
    assert.deepEqual(await api.getAgentPrompt('stable /名'), promptResponse)
    assert.deepEqual(await api.listAgentRequests('stable /名'), [pendingRequest])
    assert.deepEqual(await api.approveAgentRequest('stable /名', 'req /1', { ttl_seconds: 3600, sliding: true, label: '  override  ' }), metadata)
    assert.deepEqual(await api.approveAgentRequest('stable /名', 'req /1', { ttl_seconds: 900, sliding: false, label: '   ' }), metadata)
    await api.denyAgentRequest('stable /名', 'req /2')
    assert.deepEqual(await api.listAgentKeys('stable /名'), [metadata])
    assert.deepEqual(await api.updateAgentKey('stable /名', 'key /id', { ttl_seconds: 604800, sliding: true }), { ...metadata, ttl_seconds: 604800, sliding: true })
    assert.deepEqual(await api.updateAgentKey('stable /名', 'key /id', { sliding: false }), { ...metadata, sliding: false })
    await api.revokeAgentKey('stable /名', 'key /id')
    const rootApi = 'http://manager.test' + pathname.replace(/\/+$/, '') + '/api/agent'
    const base = rootApi + '/rooms/stable%20%2F%E5%90%8D'
    assert.deepEqual(plain(calls), [
      ['get', rootApi + '/requests'],
      ['get', rootApi + '/keys'],
      ['get', base + '/prompt'],
      ['get', base + '/requests'],
      ['post', base + '/requests/req%20%2F1/approve', { ttl_seconds: 3600, sliding: true, label: 'override' }],
      ['post', base + '/requests/req%20%2F1/approve', { ttl_seconds: 900, sliding: false }],
      ['post', base + '/requests/req%20%2F2/deny'],
      ['get', base + '/keys'],
      ['patch', base + '/keys/key%20%2Fid', { ttl_seconds: 604800, sliding: true }],
      ['patch', base + '/keys/key%20%2Fid', { sliding: false }],
      ['delete', base + '/keys/key%20%2Fid'],
    ])
    assert.deepEqual(defaults, { headers: { sentinel: 'unchanged' } })
  }
})

test('API errors retain HTTP details or the network error message', () => {
  const api = load('src/api/agent.ts', { axios: {
    create: () => ({}), isAxiosError: error => Boolean(error.isAxiosError),
  }, '@/auth': { installManagerAuthInterceptor: () => undefined } })
  for (const data of ['room unavailable\n', { error: 'room unavailable' }, { message: 'room unavailable' }]) {
    assert.equal(api.agentErrorMessage({ isAxiosError: true, response: { status: 404, data } }),
      'HTTP 404: room unavailable')
  }
  assert.equal(api.agentErrorMessage({ isAxiosError: true, response: { status: 500, data: {} } }), 'HTTP 500')
  assert.equal(api.agentErrorMessage(new Error('Network Error')), 'Network Error')
})

test('HTTP clipboard fallback selects exact text and copies synchronously in the click gesture', async () => {
  let gesture = true
  const area = textarea()
  const helper = load('src/utils/clipboard.ts', {}, {
    document: { execCommand: command => { assert.equal(command, 'copy'); assert.equal(gesture, true); return true } },
    navigator: {}, // Ordinary HTTP LAN origins need not expose navigator.clipboard.
  })
  const copied = helper.copyPrompt(area)
  gesture = false
  assert.deepEqual(area.calls, ['focus', 'select', [0, area.value.length]])
  assert.equal(await copied, true)
})

test('modern clipboard is available when selection copy is unsupported', async () => {
  const area = textarea()
  const copied = []
  const helper = load('src/utils/clipboard.ts', {}, {
    document: { execCommand: () => { throw new Error('unsupported') } },
    navigator: { clipboard: { writeText: async text => copied.push(text) } },
  })
  assert.equal(await helper.copyPrompt(area), true)
  assert.deepEqual(copied, [area.value])
})

test('denied or absent clipboard reports failure and leaves text selected for manual copy', async () => {
  for (const navigator of [{}, { clipboard: { writeText: async () => { throw new Error('denied') } } }]) {
    const area = textarea()
    const helper = load('src/utils/clipboard.ts', {}, { document: { execCommand: () => false }, navigator })
    assert.equal(await helper.copyPrompt(area), false)
    assert.deepEqual(area.calls, ['focus', 'select', [0, area.value.length]])
  }
})

test('copyText works via synchronous execCommand on HTTP origins and falls back to navigator.clipboard', async () => {
  const appended = []
  const fakeBody = {
    appendChild(el) { el.parentNode = fakeBody; appended.push(el) },
    removeChild(el) { el.parentNode = null },
  }
  const makeTextarea = () => ({
    value: '',
    style: {},
    setAttribute: () => undefined,
    focus: () => undefined,
    select: () => undefined,
    setSelectionRange: () => undefined,
  })
  const httpHelper = load('src/utils/clipboard.ts', {}, {
    document: { body: fakeBody, createElement: makeTextarea, execCommand: cmd => cmd === 'copy' },
    navigator: {},
  })
  assert.equal(await httpHelper.copyText('secret-pass'), true)
  assert.equal(appended[0].value, 'secret-pass')
  assert.equal(appended[0].parentNode, null)

  const modernCopied = []
  const modernHelper = load('src/utils/clipboard.ts', {}, {
    document: { body: fakeBody, createElement: makeTextarea, execCommand: () => false },
    navigator: { clipboard: { writeText: async v => modernCopied.push(v) } },
  })
  assert.equal(await modernHelper.copyText('https://neko.local/?pwd=abc'), true)
  assert.deepEqual(modernCopied, ['https://neko.local/?pwd=abc'])
})

test('dialog defaults to 1h, loads short prompt verbatim, copies cleanly, and polls/cleans up interval', async () => {
  const intervals = []
  const cleared = []
  let pollCount = 0
  const copies = []
  const instance = dialog({
    listAgentRequests: async () => { pollCount++; return [{ ...pendingRequest }] },
  }, async area => { copies.push(area.value); return true }, {
    setInterval: (fn, ms) => { const id = { fn, ms }; intervals.push(id); return id },
    clearInterval: id => { cleared.push(id) },
  })
  assert.equal(instance.ttlSeconds, 3600)
  assert.deepEqual(plain(instance.ttlPresets.map(preset => preset.value)), [900, 3600, 28800, 86400, 604800])
  assert.deepEqual(plain(instance.ttlOptionsFor(3600).map(preset => preset.value)), [900, 3600, 28800, 86400, 604800])
  assert.deepEqual(plain(instance.ttlOptionsFor(1800)), [
    { text: '15m', value: 900 },
    { text: '30m', value: 1800 },
    { text: '1h', value: 3600 },
    { text: '8h', value: 28800 },
    { text: '24h', value: 86400 },
    { text: '7d', value: 604800 },
  ])

  instance.$mount()
  await settle()
  assert.equal(instance.promptText, promptResponse.prompt)
  assert.equal(instance.requestUrl, promptResponse.request_url)
  assert.equal(instance.requests.length, 1)
  assert.equal(instance.requests[0].user_code, 'amber-cedar-river-stone-tiger')
  assert.deepEqual(plain(instance.getRequestDraft(instance.requests[0])), { ttl_seconds: 28800, sliding: true })
  assert.equal(intervals.length, 1)
  assert.equal(intervals[0].ms, 2500)

  // Owner edits draft before next 2.5s poll tick -> edit is preserved across poll!
  instance.setRequestDraft(instance.requests[0], { ttl_seconds: 604800, sliding: false })
  intervals[0].fn()
  await settle()
  assert.equal(pollCount, 2)
  assert.deepEqual(plain(instance.getRequestDraft(instance.requests[0])), { ttl_seconds: 604800, sliding: false })

  // Copy short prompt
  instance.$refs.prompt = textarea(instance.promptText)
  await instance.CopyPrompt()
  assert.deepEqual(copies, [promptResponse.prompt])
  assert.equal(instance.copyStatus, 'copied')

  // Destroy clears polling interval
  instance.$destroy()
  assert.deepEqual(cleared, [intervals[0]])
})

test('unresolved clipboard permission cannot hold dialog close busy', async () => {
  const permission = deferred()
  const instance = dialog({}, () => permission.promise)
  await instance.LoadPrompt()
  const copyPromise = instance.CopyPrompt()
  assert.equal(instance.busy, false)
  let closed = false
  instance.$on('close', () => { closed = true })
  instance.onDialogInput(false)
  assert.equal(closed, true)
  permission.resolve(false)
  await copyPromise
  assert.equal(instance.copyStatus, 'manual')
  instance.$destroy()
})

test('approving a pending request uses requested defaults or owner overrides, removes request, and refreshes active keys', async () => {
  const approveCalls = []
  let keyLoads = 0
  let reqLoads = 0
  const instance = dialog({
    approveAgentRequest: async (...args) => { approveCalls.push(args); return { ...metadata } },
    listAgentKeys: async () => { keyLoads++; return [{ ...metadata }] },
    listAgentRequests: async () => { reqLoads++; return [] },
  })
  // Case 1: inherit Agent's requested TTL and sliding flag
  instance.requests = [{ ...pendingRequest }]
  await instance.ApproveRequest(pendingRequest.request_id)
  await settle()
  assert.deepEqual(plain(approveCalls), [['stable-room', pendingRequest.request_id, { ttl_seconds: 28800, sliding: true }]])
  assert.deepEqual(plain(instance.requests), [])
  assert.equal(reqLoads, 1)
  assert.equal(keyLoads, 1)
  assert.equal(instance.keys.length, 1)
  assert.equal(instance.busy, false)

  // Case 2: owner overrides TTL and sliding before approving
  const secondReq = { ...pendingRequest, request_id: 'req-override', requested_ttl_seconds: 900, requested_sliding: false }
  instance.requests = [secondReq]
  instance.setRequestDraft(secondReq, { ttl_seconds: 86400, sliding: true })
  await instance.ApproveRequest(secondReq.request_id)
  await settle()
  assert.deepEqual(plain(approveCalls[1]), ['stable-room', 'req-override', { ttl_seconds: 86400, sliding: true }])
  assert.equal(instance.requestDrafts['req-override'], undefined)
  instance.$destroy()
})

test('inline key updates PATCH TTL/sliding in place, ignore no-ops, and handle errors cleanly', async () => {
  const patchCalls = []
  const patchDeferred = deferred()
  const updatedKey = {
    ...metadata,
    ttl_seconds: 604800,
    sliding: true,
    expires_at: '2026-01-08T00:00:10Z',
  }
  const instance = dialog({
    updateAgentKey: (...args) => {
      patchCalls.push(args)
      return patchDeferred.promise
    },
  })
  instance.keys = [{ ...metadata }]

  // No-op update with identical value skips network call
  await instance.UpdateKey(metadata.key_id, { ttl_seconds: 3600 })
  await instance.UpdateKey(metadata.key_id, { sliding: false })
  assert.equal(patchCalls.length, 0)

  // Real update sets busy state until resolved and updates key in place
  const promise = instance.UpdateKey(metadata.key_id, { ttl_seconds: 604800 })
  assert.equal(instance.busy, true)
  assert.equal(instance.updatingKeyId, metadata.key_id)
  patchDeferred.resolve(updatedKey)
  await promise
  assert.deepEqual(plain(patchCalls), [['stable-room', metadata.key_id, { ttl_seconds: 604800 }]])
  assert.deepEqual(plain(instance.keys), [updatedKey])
  assert.equal(instance.busy, false)
  assert.equal(instance.updateError, '')

  // Failed PATCH retains existing key state and surfaces updateError
  const failing = dialog({
    updateAgentKey: async () => { throw new Error('HTTP 404: temporary key not found in this room') },
  })
  failing.keys = [{ ...metadata }]
  await failing.UpdateKey(metadata.key_id, { sliding: true })
  assert.equal(failing.keys[0].sliding, false)
  assert.match(failing.updateError, /404/)
  assert.equal(failing.busy, false)
  instance.$destroy()
  failing.$destroy()
})

test('denying a pending request removes it and reports errors cleanly on failure', async () => {
  const denyCalls = []
  const instance = dialog({
    denyAgentRequest: async (...args) => { denyCalls.push(args) },
    listAgentRequests: async () => [],
  })
  instance.requests = [{ ...pendingRequest }]
  await instance.DenyRequest(pendingRequest.request_id)
  await settle()
  assert.deepEqual(denyCalls, [['stable-room', pendingRequest.request_id]])
  assert.deepEqual(plain(instance.requests), [])
  assert.equal(instance.busy, false)

  const failing = dialog({
    denyAgentRequest: async () => { throw new Error('deny rejected') },
  })
  failing.requests = [{ ...pendingRequest }]
  await failing.DenyRequest(pendingRequest.request_id)
  assert.equal(failing.requests.length, 1)
  assert.match(failing.actionError, /deny rejected/)
  assert.equal(failing.busy, false)
  instance.$destroy()
  failing.$destroy()
})

test('prompt, requests, and list failures remain visible and release busy state', async () => {
  const instance = dialog({
    getAgentPrompt: async () => { throw new Error('prompt rejected') },
    listAgentRequests: async () => { throw new Error('requests rejected') },
    approveAgentRequest: async () => { throw new Error('approve rejected') },
    listAgentKeys: async () => { throw new Error('list rejected') },
  })
  await instance.LoadPrompt()
  await instance.LoadRequests(false)
  await instance.ApproveRequest('req-1234')
  await instance.LoadKeys()
  assert.match(instance.promptError, /prompt rejected/)
  assert.match(instance.requestsError, /requests rejected/)
  assert.match(instance.actionError, /approve rejected/)
  assert.match(instance.listError, /list rejected/)
  assert.equal(instance.busy, false)
  assert.equal(instance.loading, false)
  instance.$destroy()
})

test('stale list and request poll responses cannot resurrect older state', async () => {
  const firstKeys = deferred(), secondKeys = deferred()
  let keyCall = 0
  const firstReqs = deferred(), secondReqs = deferred()
  let reqCall = 0
  const instance = dialog({
    listAgentKeys: () => (++keyCall === 1 ? firstKeys : secondKeys).promise,
    listAgentRequests: () => (++reqCall === 1 ? firstReqs : secondReqs).promise,
  })
  const olderKeys = instance.LoadKeys(), newerKeys = instance.LoadKeys()
  secondKeys.resolve([])
  await newerKeys
  firstKeys.resolve([metadata])
  await olderKeys
  assert.deepEqual(plain(instance.keys), [])
  assert.equal(instance.loading, false)

  const olderReqs = instance.LoadRequests(true), newerReqs = instance.LoadRequests(true)
  secondReqs.resolve([])
  await newerReqs
  firstReqs.resolve([pendingRequest])
  await olderReqs
  assert.deepEqual(plain(instance.requests), [])
  instance.$destroy()
})

test('revocation waits for DELETE, then removes metadata', async () => {
  const deletion = deferred()
  const calls = []
  const instance = dialog({ revokeAgentKey: (...args) => { calls.push(args); return deletion.promise } })
  instance.keys = [{ ...metadata }]
  const result = instance.RevokeKey(metadata.key_id)
  assert.equal(instance.keys.length, 1)
  assert.equal(instance.busy, true)
  deletion.resolve()
  await result
  assert.deepEqual(calls, [['stable-room', metadata.key_id]])
  assert.deepEqual(plain(instance.keys), [])
  assert.equal(instance.busy, false)
  instance.$destroy()
})

test('failed revocation retains the key and shows its error', async () => {
  const instance = dialog({ revokeAgentKey: async () => { throw new Error('revoke rejected') } })
  instance.keys = [{ ...metadata }]
  await instance.RevokeKey(metadata.key_id)
  assert.equal(instance.keys.length, 1)
  assert.match(instance.revokeError, /revoke rejected/)
  assert.equal(instance.busy, false)
  instance.$destroy()
})

test('ported room defaults keep Profile/Downloads independent across instances and resets', () => {
  const enums = {
    BrowserPolicyTypeEnum: { chromium: 'chromium', firefox: 'firefox' },
    RoomMountTypeEnum: { private: 'private', public: 'public' },
  }
  const state = load('src/store/state.ts', { '@/api/index': enums }).state
  state.roomsConfig.neko_images = ['truenas-neko-chromium-cdp:3.2.0-1']
  const Component = load('src/components/RoomsCreate.vue', {
    '@/api/index': enums, '@/utils/random': { randomPassword: () => '' },
    '@/utils/room-name': load('src/utils/room-name.ts'),
    '@/utils/neko-image': load('src/utils/neko-image.ts'),
  }).default
  const create = () => new Component({ beforeCreate() { this.$store = { state } } })
  const first = create(), second = create()
  first.data.neko_image = state.roomsConfig.neko_images[0]
  assert.equal(first.data.api_version, 3)
  assert.equal(first.data.screen, '1920x1080@30')
  assert.equal(first.data.resources.shm_size, 2147483648)
  assert.equal(first.browserPolicyContent.developer_tools, true)
  assert.equal(first.browserPolicyContent.persistent_data, true)
  assert.equal(first.browserPolicyConfig.profile, '/home/neko/profile')
  assert.notEqual(first.data.mounts, second.data.mounts)
  assert.notEqual(first.data.resources, second.data.resources)
  assert.notEqual(first.browserPolicyContent.extensions, second.browserPolicyContent.extensions)
  assert.equal(first.data.mounts.length, 2)
  assert.equal(first.data.profile_id, '')
  state.profiles = [{ id: 'available', name: 'Retained identity' }, { id: 'bound', name: 'Busy identity', room_id: 'existing', room_name: 'Original' }]
  assert.deepEqual(plain(first.profileOptions), [
    { text: 'Create a new durable profile', value: '' },
    { text: 'Retained identity (available)', profileName: 'Retained identity', binding: 'Available — will reuse directly', value: 'available' },
    { text: 'Busy identity (bound) — bound to Original', profileName: 'Busy identity', binding: 'In use by Original — will fork an independent copy', value: 'bound' },
  ])
  first.data.profile_id = 'bound'
  first.onProfileChange('bound')
  assert.equal(first.selectedProfileBound, true)
  assert.equal(first.willForkProfile, true)
  first.data.profile_id = 'available'
  first.onProfileChange('available')
  assert.equal(first.selectedProfileBound, false)
  assert.equal(first.willForkProfile, false)
  first.data.clone_profile = true
  assert.equal(first.willForkProfile, true)
  first.data.profile_id = ''
  first.onProfileChange('')
  assert.equal(first.willForkProfile, false)
  assert.equal(second.data.mounts.length, 2)
  first.$refs.form = { resetValidation: () => undefined }
  first.Clear()
  assert.equal(first.data.mounts.length, 2)
  assert.notEqual(first.data.mounts, state.defaultRoomSettings.mounts)
  first.$destroy()
  second.$destroy()
})

test('Vue templates compile; Agent dialog uses Device Approval exclusively and lists no raw keys', () => {
  for (const file of ['AgentAccess.vue', 'RoomsList.vue', 'RoomsCreate.vue', 'RoomsQuick.vue', 'Pull.vue', 'RoomInfo.vue']) {
    const source = readFileSync(resolve(root, 'src/components', file), 'utf8')
    const template = compiler.parseComponent(source).template.content
    assert.deepEqual(compiler.compile(template).errors, [], file)
    if (file === 'RoomsList.vue') {
      assert.match(template, /agentRoomName = item\.name/)
      assert.match(template, /AgentAccess v-if="agentRoomName"/)
    } else if (file === 'AgentAccess.vue') {
      assert.doesNotMatch(template, /Create temporary key/)
      assert.match(template, /Copy Agent instructions/)
      assert.match(template, /Pending approvals/)
      assert.match(template, /req\.user_code/)
      assert.match(template, /req\.requested_ttl_seconds/)
      assert.match(template, /req\.requested_sliding/)
      assert.match(template, /ApproveRequest/)
      assert.match(template, /DenyRequest/)
      assert.match(template, /UpdateKey/)
      assert.match(template, /key\.ttl_seconds/)
      assert.match(template, /key\.sliding/)
      assert.match(template, /key\.access_count/)
      assert.match(template, /key\.last_used_at/)
      assert.doesNotMatch(template, /\{\{\s*key\.(key|prompt|cdp_url)\s*\}\}/)
      assert.match(template, /Approved keys persist across Manager restarts until expired or revoked/)
      assert.match(template, /Automatic copy failed/)
      const style = compiler.parseComponent(source).styles[0].content
      const badgeRule = style.match(/\.user-code-badge\s*\{([^}]*)\}/)[1]
      assert.match(badgeRule, /white-space:\s*normal/)
      assert.match(badgeRule, /overflow-wrap:\s*anywhere/)
      assert.match(badgeRule, /height:\s*auto/)
      assert.match(badgeRule, /max-width:\s*100%/)
      assert.doesNotMatch(badgeRule, /white-space:\s*nowrap/)
    }
  }
})
