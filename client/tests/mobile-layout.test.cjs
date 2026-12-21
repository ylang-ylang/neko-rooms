const assert = require('node:assert/strict')
const { readFileSync } = require('node:fs')
const { createRequire } = require('node:module')
const { resolve } = require('node:path')
const { test } = require('node:test')
const { runInNewContext } = require('node:vm')
const ts = require('typescript')
const compiler = require('vue-template-compiler')
const Vue = require('vue')

const root = resolve(__dirname, '..')
const config = ts.readConfigFile(resolve(root, 'tsconfig.json'), ts.sys.readFile).config
const options = ts.convertCompilerOptionsFromJson(config.compilerOptions, root).options

function read(relPath) {
  return readFileSync(resolve(root, relPath), 'utf8')
}

function parseSfc(relPath) {
  const sfc = compiler.parseComponent(read(relPath))
  assert.deepEqual(compiler.compile(sfc.template.content).errors, [], relPath)
  return sfc
}

test('global stylesheet allows vertical scrolling on /manage/ without locking html/body', () => {
  const scss = read('src/assets/styles/main.scss')
  assert.doesNotMatch(scss, /overflow:\s*hidden\b/)
  assert.match(scss, /html\s*\{[^}]*overflow-y:\s*auto;/s)
})

test('App.vue avoids nested fill-height container, strips header/footer clutter, and keeps Sign out', () => {
  const sfc = parseSfc('src/App.vue')
  const template = sfc.template.content
  const style = sfc.styles.map(block => block.content).join('\n')

  assert.doesNotMatch(template, /fill-height/)
  assert.match(template, /<v-main>\s*<Home \/>\s*<\/v-main>/s)
  assert.match(template, /neko-rooms/)
  assert.match(template, /Sign out/)
  assert.doesNotMatch(template, /m1k1o|github\.com|<v-footer|auth\.username|app-bar-user/)
  assert.doesNotMatch(style, /\.app-bar-user/)

  const indexHtml = read('public/index.html')
  assert.doesNotMatch(indexHtml, /m1k1o|Selfhosted collaborative browser|<p>/)
})

test('Home.vue renders compact inline Ports status chip, removes circular gauge and Image tools/Pull, and uses responsive flex toolbar', () => {
  const sfc = parseSfc('src/views/Home.vue')
  const template = sfc.template.content
  const style = sfc.styles.map(block => block.content).join('\n')

  assert.doesNotMatch(template, /position:\s*absolute/)
  assert.doesNotMatch(template, /translate\(-50%,\s*-100%\)/)
  assert.doesNotMatch(template, /<v-progress-circular/)
  assert.match(template, /class="ports-status\b/)
  assert.match(template, /<v-col cols="12" sm="auto"/)
  assert.match(template, /<v-col cols="12" sm class="home-actions d-flex flex-wrap align-center justify-sm-end/)
  assert.doesNotMatch(template, /<(Profiles|RoomsQuick)\s+class="mr-3"/)
  assert.doesNotMatch(template, /Image tools|showImageTools|showImageColumn|show-image-column|<Pull\b/)
  assert.doesNotMatch(sfc.script.content, /Pull|showImageTools|showImageColumn|gaugeSize|gaugeWidth/)
  assert.doesNotMatch(style, /\.image-tools/)
  assert.match(style, /\.home-actions\s*\{[^}]*gap:/s)

  const filename = resolve(root, 'src/views/Home.vue')
  const exportsObject = {}
  const localRequire = createRequire(filename)
  const stub = Vue.extend({})
  const mocks = {
    '@/components/RoomsList.vue': stub,
    '@/components/RoomsQuick.vue': stub,
    '@/components/RoomsCreate.vue': stub,
    '@/components/Profiles.vue': stub,
    '@/api/index': {},
  }
  runInNewContext(ts.transpileModule(sfc.script.content, {
    compilerOptions: { ...options, module: ts.ModuleKind.CommonJS },
    fileName: filename,
  }).outputText, {
    exports: exportsObject,
    require: name => mocks[name] || localRequire(name),
  }, { filename })

  const Home = exportsObject.default
  const sseStub = { addEventListener: () => undefined, close: () => undefined }
  const dispatch = async action => (action === 'EVENTS_SSE' ? sseStub : undefined)

  const instance = new Home({
    beforeCreate() {
      this.$store = {
        state: {
          rooms: [{ max_connections: 0 }, { max_connections: 0 }],
          roomsConfig: { connections: 10 },
        },
        dispatch,
      }
    },
  })
  assert.equal(instance.configConnections, 10)
  assert.equal(instance.usedConnections, 2)
  assert.equal('showImageTools' in instance, false)
  assert.equal('showImageColumn' in instance, false)
  instance.$destroy()
})

test('RoomsList.vue styles mobile rows as distinct cards and overrides room-name/actions cleanly below 600px', () => {
  const sfc = parseSfc('src/components/RoomsList.vue')
  const style = sfc.styles[0].content

  assert.match(style, /\.room-list\.v-data-table--mobile\s*::v-deep\s*tbody\s*\{[^}]*gap:\s*12px;/s)
  assert.match(style, /\.room-list\.v-data-table--mobile\s*::v-deep\s*tr\.v-data-table__mobile-table-row\s*\{[^}]*display:\s*block;[^}]*border:\s*1px solid rgba\(255,\s*255,\s*255,\s*0\.14\);[^}]*border-radius:\s*8px;/s)
  assert.match(style, /\.room-list\.v-data-table--mobile\s*::v-deep\s*td\.v-data-table__mobile-row\s*\{[^}]*rgba\(255,\s*255,\s*255,\s*0\.06\)/s)
  assert.match(style, /\.room-list\.v-data-table--mobile\s*::v-deep\s*\.v-data-table__mobile-row__header\s*\{[^}]*flex-shrink:\s*0;[^}]*margin-right:\s*12px;/s)
  assert.match(style, /\.room-list\.v-data-table--mobile\s*::v-deep\s*\.v-data-table__mobile-row__cell\s*\{[^}]*min-width:\s*0;/s)
  assert.match(style, /@media \(max-width: 599px\)\s*\{[\s\S]*\.room-name\s*\{[^}]*width:\s*auto;[^}]*min-width:\s*0;[^}]*max-width:\s*100%;/s)
  assert.match(style, /@media \(max-width: 599px\)\s*\{[\s\S]*\.room-actions\s*\{[^}]*flex-wrap:\s*wrap;/s)
})

test('dialogs wrap buttons, stack columns on xs, and prevent narrow-screen horizontal overflow', () => {
  const create = parseSfc('src/components/RoomsCreate.vue')
  assert.match(create.template.content, /<v-card-actions class="create-actions flex-wrap justify-end">/)
  assert.doesNotMatch(create.template.content, /<v-col(\s+class="[^"]*")?>\s*<v-text-field\s+label="User password"/s)
  assert.match(create.template.content, /v-expansion-panels[^>]*create-advanced-panels/)
  assert.match(create.styles[0].content, /\.create-actions\s*\{\s*gap:\s*8px;\s*\}/)

  const agent = parseSfc('src/components/AgentAccess.vue')
  assert.match(agent.template.content, /class="copy-prompt-btn my-3"/)
  assert.match(agent.styles[0].content, /\.copy-prompt-btn\s*\{[^}]*max-width:\s*100%;[^}]*white-space:\s*normal;/s)
  assert.match(agent.styles[0].content, /\.copy-prompt-btn\s*::v-deep\s*\.v-btn__content\s*\{[^}]*white-space:\s*normal;/s)
  assert.match(agent.styles[0].content, /\.pending-request-main\s*\{[^}]*flex-direction:\s*column;/s)

  const pull = parseSfc('src/components/Pull.vue')
  assert.match(pull.template.content, /<v-card-actions class="pull-actions flex-wrap justify-end">/)
  assert.match(pull.styles[0].content, /\.pull-log pre\s*\{[^}]*white-space:\s*pre-wrap;[^}]*overflow-wrap:\s*anywhere;/s)

  const info = parseSfc('src/components/RoomInfo.vue')
  assert.match(info.template.content, /Display name/)
  assert.doesNotMatch(info.template.content, /Dispaly name/)
  assert.match(info.template.content, /Technical details/)
  assert.match(info.styles[0].content, /\.room-info\s*::v-deep\s*td/)
  assert.match(info.styles[0].content, /@media \(max-width: 599px\)\s*\{[\s\S]*\.room-info-access-row\s*\{[^}]*flex-direction:\s*column;/s)

  const link = parseSfc('src/components/RoomLink.vue')
  assert.match(link.template.content, /class="room-link d-flex align-center flex-wrap"/)
  assert.match(link.template.content, /data-action="copy-password"/)
  assert.match(link.template.content, /data-action="copy-link"/)
  assert.match(link.template.content, /data-action="open-room"/)
  assert.match(link.styles[0].content, /\.room-link\s*\{[^}]*gap:\s*8px;[^}]*min-width:\s*0;/s)
})
