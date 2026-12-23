<template>
  <div class="room-info">
    <div v-if="settingsLoading" class="text-center py-8">
      <v-progress-circular
        :size="40"
        :width="4"
        color="blue"
        indeterminate
      ></v-progress-circular>
    </div>

    <v-alert
      v-else-if="!settings"
      border="left"
      type="warning"
      dense
      outlined
      class="mb-0"
    >
      <strong>Room not loaded.</strong> Check your connectivity or try recreating the room.
    </v-alert>

    <template v-else>
      <!-- Access & Passwords -->
      <section class="room-info-section room-info-access">
        <div class="room-info-section-title">Access</div>
        <div class="room-info-access-rows">
          <div class="room-info-access-row">
            <span class="room-info-access-label">User</span>
            <div class="room-info-access-control">
              <RoomLink
                :roomId="roomId"
                :room="room"
                :password="settings.user_pass"
                username="user"
                label="Open room"
              />
            </div>
          </div>
          <div class="room-info-access-row">
            <span class="room-info-access-label">Admin</span>
            <div class="room-info-access-control">
              <RoomLink
                :roomId="roomId"
                :room="room"
                :password="settings.admin_pass"
                username="admin"
                label="Open room"
              />
            </div>
          </div>
        </div>
      </section>

      <!-- Compact Essentials Summary -->
      <section class="room-info-section room-info-essentials">
        <div class="room-info-summary-grid">
          <div v-if="settings.profile_id" class="room-info-summary-item">
            <span class="room-info-field-label">Browser profile</span>
            <span class="room-info-field-value text-break">{{ settings.profile_name || settings.profile_id }}</span>
          </div>

          <div v-if="settings.screen" class="room-info-summary-item">
            <span class="room-info-field-label">Screen</span>
            <span class="room-info-field-value">{{ settings.screen }}</span>
          </div>

          <div v-if="!usesMux" class="room-info-summary-item">
            <span class="room-info-field-label">Max connections</span>
            <span class="room-info-field-value">
              <template v-if="settings.max_connections > 0">{{ settings.max_connections }}</template>
              <span v-else class="grey--text">Unlimited (mux)</span>
            </span>
          </div>

          <div class="room-info-summary-item room-info-summary-item--wide">
            <span class="room-info-field-label">Neko image</span>
            <div class="room-info-image d-flex align-center flex-wrap">
              <span class="room-info-image-name text-break" :title="settings.neko_image">
                {{ formattedImage.short || settings.neko_image }}
              </span>
              <v-tooltip v-if="room && room.is_outdated" bottom open-delay="300">
                <template v-slot:activator="{ on, attrs }">
                  <v-icon v-bind="attrs" v-on="on" small class="ml-1 flex-shrink-0" color="warning">mdi-update</v-icon>
                </template>
                <span>This image is outdated. Recreate room to update it.</span>
              </v-tooltip>
              <RoomActionBtn
                action="recreate"
                :roomId="roomId"
                :disabled="!room"
                class="ml-1 flex-shrink-0"
                @done="onRecreated"
              />
            </div>
          </div>
        </div>
      </section>

      <!-- Online Members -->
      <section class="room-info-section room-info-members">
        <div class="room-info-members-header d-flex align-center justify-space-between">
          <div class="d-flex align-center">
            <span class="room-info-section-title mb-0">Online members</span>
            <v-chip
              v-if="stats"
              x-small
              label
              outlined
              color="blue lighten-2"
              class="ml-2"
            >
              {{ memberCountLabel }}
            </v-chip>
          </div>
          <v-tooltip bottom open-delay="250">
            <template v-slot:activator="{ on, attrs }">
              <v-btn
                v-bind="attrs"
                v-on="on"
                icon
                small
                :loading="statsLoading"
                :disabled="!room || !room.running"
                aria-label="Refresh online members"
                @click="LoadStats"
              >
                <v-icon small>mdi-refresh</v-icon>
              </v-btn>
            </template>
            <span>Refresh online members</span>
          </v-tooltip>
        </div>

        <div v-if="!room || !room.running" class="room-info-muted-note mt-2">
          Room is not running.
        </div>

        <div v-else-if="statsErr" class="room-info-muted-note mt-2" :class="isStarting ? 'blue--text text--lighten-2' : 'amber--text text--lighten-2'">
          <template v-if="isStarting">
            Room is starting — member list will be available shortly.
          </template>
          <template v-else>
            Member stats unavailable: {{ statsErr }}
          </template>
        </div>

        <template v-else-if="stats">
          <v-simple-table v-if="stats.members.length > 0" dense class="room-info-members-table mt-2">
            <template v-slot:default>
              <thead>
                <tr>
                  <th>Display name</th>
                  <th class="text-right">Status</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="member in stats.members" :key="member.id">
                  <td class="font-weight-medium">{{ member.displayname }}</td>
                  <td class="text-right">
                    <div class="room-member-badges d-inline-flex align-center justify-end flex-wrap">
                      <v-chip
                        v-if="stats.host == member.id"
                        x-small
                        label
                        outlined
                        color="teal lighten-2"
                      >
                        <v-icon left x-small>mdi-keyboard</v-icon>
                        Host
                      </v-chip>
                      <v-chip
                        v-if="member.admin"
                        x-small
                        label
                        outlined
                        color="blue lighten-2"
                      >
                        <v-icon left x-small>mdi-shield-check</v-icon>
                        Admin
                      </v-chip>
                      <v-chip
                        v-if="member.muted"
                        x-small
                        label
                        outlined
                        color="error"
                      >
                        <v-icon left x-small>mdi-volume-mute</v-icon>
                        Muted
                      </v-chip>
                      <span
                        v-if="stats.host != member.id && !member.admin && !member.muted"
                        class="text-caption grey--text"
                      >
                        Viewer
                      </span>
                    </div>
                  </td>
                </tr>
              </tbody>
            </template>
          </v-simple-table>
          <div v-else class="room-info-muted-note mt-2">
            No members online
          </div>
        </template>
      </section>

      <!-- Technical Details (collapsed by default) -->
      <v-expansion-panels v-model="technicalPanel" flat class="room-info-technical mt-3">
        <v-expansion-panel class="room-info-technical-panel">
          <v-expansion-panel-header class="room-info-technical-header px-3 py-2">
            <span class="text-caption font-weight-medium text-uppercase grey--text text--lighten-1">
              Technical details
            </span>
          </v-expansion-panel-header>
          <v-expansion-panel-content class="room-info-technical-body">
            <div v-if="technicalDetailsOpen" class="room-info-tech-sections">
              <!-- Container & Control -->
              <div class="room-info-tech-group">
                <div class="room-info-tech-group-title">Container</div>
                <v-simple-table dense class="room-info-kv-table">
                  <template v-slot:default>
                    <tbody>
                      <tr>
                        <th>Full image</th>
                        <td class="room-info-mono">{{ settings.neko_image }}</td>
                      </tr>
                      <tr v-if="settings.profile_id">
                        <th>Profile ID</th>
                        <td class="room-info-mono">{{ settings.profile_id }}</td>
                      </tr>
                      <tr>
                        <th>Control protection</th>
                        <td>{{ settings.control_protection ? 'Enabled' : 'Disabled' }}</td>
                      </tr>
                      <tr>
                        <th>Implicit control</th>
                        <td>{{ settings.implicit_control ? 'Enabled' : 'Disabled' }}</td>
                      </tr>
                    </tbody>
                  </template>
                </v-simple-table>
              </div>

              <!-- Media (only non-empty / non-zero values) -->
              <div v-if="mediaRows.length > 0" class="room-info-tech-group">
                <div class="room-info-tech-group-title">Media</div>
                <v-simple-table dense class="room-info-kv-table">
                  <template v-slot:default>
                    <tbody>
                      <tr v-for="row in mediaRows" :key="row.label">
                        <th>{{ row.label }}</th>
                        <td :class="{ 'room-info-mono': row.mono }">{{ row.value }}</td>
                      </tr>
                    </tbody>
                  </template>
                </v-simple-table>
              </div>

              <!-- Environment variables (hidden when empty) -->
              <div v-if="hasEnvs" class="room-info-tech-group">
                <div class="room-info-tech-group-title">Environment variables</div>
                <v-simple-table dense class="room-info-kv-table">
                  <template v-slot:default>
                    <tbody>
                      <tr v-for="(val, key) in settings.envs" :key="key">
                        <th class="room-info-mono">{{ key }}</th>
                        <td class="room-info-mono">{{ val }}</td>
                      </tr>
                    </tbody>
                  </template>
                </v-simple-table>
              </div>

              <!-- Labels (hidden when empty) -->
              <div v-if="hasLabels" class="room-info-tech-group">
                <div class="room-info-tech-group-title">Labels</div>
                <v-simple-table dense class="room-info-kv-table">
                  <template v-slot:default>
                    <tbody>
                      <tr v-for="(val, key) in settings.labels" :key="key">
                        <th class="room-info-mono">{{ key }}</th>
                        <td class="room-info-mono">{{ val }}</td>
                      </tr>
                    </tbody>
                  </template>
                </v-simple-table>
              </div>

              <!-- Mounts (hidden when empty) -->
              <div v-if="hasMounts" class="room-info-tech-group">
                <div class="room-info-tech-group-title">Mounts</div>
                <v-simple-table dense class="room-info-kv-table">
                  <template v-slot:default>
                    <tbody>
                      <tr v-for="({ type, host_path, container_path }, index) in settings.mounts" :key="index">
                        <td class="room-info-mono">
                          {{ host_path }}
                          <v-chip x-small label class="ml-1">{{ type }}</v-chip>
                        </td>
                        <td class="room-info-mono">{{ container_path }}</td>
                      </tr>
                    </tbody>
                  </template>
                </v-simple-table>
              </div>

              <!-- Resources (only configured values; hidden when none set) -->
              <div v-if="hasResources" class="room-info-tech-group">
                <div class="room-info-tech-group-title">Resources</div>
                <v-simple-table dense class="room-info-kv-table">
                  <template v-slot:default>
                    <tbody>
                      <tr v-if="settings.resources && settings.resources.nano_cpus">
                        <th>CPUs</th>
                        <td :title="String(settings.resources.nano_cpus)">{{ settings.resources.nano_cpus | nanocpus }}</td>
                      </tr>
                      <tr v-if="settings.resources && settings.resources.memory">
                        <th>Memory</th>
                        <td :title="String(settings.resources.memory)">{{ settings.resources.memory | memory }}</td>
                      </tr>
                      <tr v-if="settings.resources && settings.resources.cpu_shares">
                        <th>CPU shares</th>
                        <td :title="String(settings.resources.cpu_shares)">{{ settings.resources.cpu_shares }}</td>
                      </tr>
                      <tr v-if="settings.resources && settings.resources.shm_size">
                        <th>Shared memory</th>
                        <td :title="String(settings.resources.shm_size)">{{ settings.resources.shm_size | memory }}</td>
                      </tr>
                      <tr v-if="settings.resources && settings.resources.gpus && settings.resources.gpus.length > 0">
                        <th>GPUs</th>
                        <td>{{ settings.resources.gpus.join(', ') }}</td>
                      </tr>
                      <tr v-if="settings.resources && settings.resources.devices && settings.resources.devices.length > 0">
                        <th>Devices</th>
                        <td class="room-info-mono">{{ settings.resources.devices.join(', ') }}</td>
                      </tr>
                    </tbody>
                  </template>
                </v-simple-table>
              </div>

              <!-- Network (hidden when hostname and DNS are both empty) -->
              <div v-if="hasNetwork" class="room-info-tech-group">
                <div class="room-info-tech-group-title">Network</div>
                <v-simple-table dense class="room-info-kv-table">
                  <template v-slot:default>
                    <tbody>
                      <tr v-if="hasHostname">
                        <th>Hostname</th>
                        <td class="room-info-mono">{{ settings.hostname }}</td>
                      </tr>
                      <tr v-if="hasDns">
                        <th>DNS</th>
                        <td class="room-info-mono">{{ settings.dns.join(', ') }}</td>
                      </tr>
                    </tbody>
                  </template>
                </v-simple-table>
              </div>

              <!-- Browser policy (hidden when unset) -->
              <div v-if="settings.browser_policy" class="room-info-tech-group">
                <div class="room-info-tech-group-title">Browser policy</div>
                <v-simple-table dense class="room-info-kv-table">
                  <template v-slot:default>
                    <tbody>
                      <tr>
                        <th>Type</th>
                        <td>{{ settings.browser_policy.type }}</td>
                      </tr>
                      <tr>
                        <th>Path</th>
                        <td class="room-info-mono">{{ settings.browser_policy.path }}</td>
                      </tr>
                      <tr v-if="policyExtensions.length > 0">
                        <th>Extensions</th>
                        <td>{{ policyExtensions.join(', ') }}</td>
                      </tr>
                      <tr v-if="settings.browser_policy.content">
                        <th>Developer tools</th>
                        <td>{{ settings.browser_policy.content.developer_tools ? 'Enabled' : 'Disabled' }}</td>
                      </tr>
                      <tr v-if="settings.browser_policy.content">
                        <th>Persistent data</th>
                        <td>{{ settings.browser_policy.content.persistent_data ? 'Enabled' : 'Disabled' }}</td>
                      </tr>
                    </tbody>
                  </template>
                </v-simple-table>
              </div>
            </div>
          </v-expansion-panel-content>
        </v-expansion-panel>
      </v-expansion-panels>
    </template>
  </div>
</template>

<script lang="ts">
import { Vue, Component, Prop, Watch } from 'vue-property-decorator'
import { AxiosError } from 'axios'
import RoomLink from './RoomLink.vue'
import RoomActionBtn from './RoomActionBtn.vue'
import { formatNekoImage, CompactNekoImage } from '@/utils/neko-image'

import {
  RoomStats,
  RoomMember,
  RoomSettings,
  RoomEntry,
} from '@/api/index'

interface MediaRow {
  label: string;
  value: string;
  mono?: boolean;
}

@Component({
  components: {
    RoomLink,
    RoomActionBtn,
  }
})
export default class RoomInfo extends Vue {
  @Prop(String) readonly roomId!: string

  public statsLoading = false
  public statsErr = ''
  public stats: RoomStats | null = null

  public settingsLoading = false
  public settings: RoomSettings | null = null
  public technicalPanel: number | null | undefined = null

  get technicalDetailsOpen(): boolean {
    return this.technicalPanel === 0
  }

  get room(): RoomEntry | undefined {
    return this.$store.state.rooms.find(({ id }: RoomEntry) => id == this.roomId)
  }

  get formattedImage(): CompactNekoImage {
    return formatNekoImage(this.settings?.neko_image)
  }

  get usesMux(): boolean {
    return Boolean(this.$store.state.roomsConfig.uses_mux)
  }

  get isStarting(): boolean {
    return Boolean(this.room?.status && this.room.status.includes('starting'))
  }

  get memberCountLabel(): string {
    if (!this.stats) return '0'
    const maxConn = this.settings?.max_connections ?? 0
    if (!this.usesMux && maxConn > 0) {
      return `${this.stats.connections ?? 0} / ${maxConn}`
    }
    return String((this.stats.members || []).length)
  }

  get mediaRows(): MediaRow[] {
    if (!this.settings) return []
    const rows: MediaRow[] = []
    if (this.settings.video_codec) {
      rows.push({ label: 'Video codec', value: this.settings.video_codec })
    }
    if (this.settings.video_bitrate && Number(this.settings.video_bitrate) > 0) {
      rows.push({ label: 'Video bitrate', value: `${this.settings.video_bitrate} kbps` })
    }
    if (this.settings.video_max_fps && Number(this.settings.video_max_fps) > 0) {
      rows.push({ label: 'Video max FPS', value: String(this.settings.video_max_fps) })
    }
    if (this.settings.video_pipeline && this.settings.video_pipeline.trim()) {
      rows.push({ label: 'Video pipeline', value: this.settings.video_pipeline.trim(), mono: true })
    }
    if (this.settings.audio_codec) {
      rows.push({ label: 'Audio codec', value: this.settings.audio_codec })
    }
    if (this.settings.audio_bitrate && Number(this.settings.audio_bitrate) > 0) {
      rows.push({ label: 'Audio bitrate', value: `${this.settings.audio_bitrate} kbps` })
    }
    if (this.settings.audio_pipeline && this.settings.audio_pipeline.trim()) {
      rows.push({ label: 'Audio pipeline', value: this.settings.audio_pipeline.trim(), mono: true })
    }
    if (this.settings.broadcast_pipeline && this.settings.broadcast_pipeline.trim()) {
      rows.push({ label: 'Broadcast pipeline', value: this.settings.broadcast_pipeline.trim(), mono: true })
    }
    return rows
  }

  get hasEnvs(): boolean {
    return Boolean(this.settings?.envs && Object.keys(this.settings.envs).length > 0)
  }

  get hasLabels(): boolean {
    return Boolean(this.settings?.labels && Object.keys(this.settings.labels).length > 0)
  }

  get hasMounts(): boolean {
    return Boolean(this.settings?.mounts && this.settings.mounts.length > 0)
  }

  get hasResources(): boolean {
    const r = this.settings?.resources
    if (!r) return false
    return Boolean(
      r.nano_cpus ||
      r.memory ||
      r.cpu_shares ||
      r.shm_size ||
      (r.gpus && r.gpus.length > 0) ||
      (r.devices && r.devices.length > 0)
    )
  }

  get hasHostname(): boolean {
    return Boolean(this.settings?.hostname && this.settings.hostname.trim())
  }

  get hasDns(): boolean {
    return Boolean(this.settings?.dns && this.settings.dns.length > 0)
  }

  get hasNetwork(): boolean {
    return this.hasHostname || this.hasDns
  }

  get policyExtensions(): string[] {
    const exts = this.settings?.browser_policy?.content?.extensions
    if (!exts || exts.length === 0) return []
    return this.BrowserExtensions(exts)
  }

  onRecreated(recreated?: RoomEntry): void {
    if (recreated?.id) {
      this.$emit('recreated', recreated.id)
    } else {
      this.$emit('close')
    }
  }

  @Watch('roomId', { immediate: true })
  async SetRoomId(roomId: string): Promise<void> {
    this.stats = null
    this.statsErr = ''
    this.settings = null
    this.technicalPanel = null
    if (!roomId) {
      this.settingsLoading = false
      return
    }
    this.settingsLoading = true

    try {
      this.settings = await this.$store.dispatch('ROOMS_SETTINGS', roomId)
      if (this.room?.running) {
        this.LoadStats()
      }
    } catch (e) {
      const response = (e as AxiosError).response
      if (response) {
        this.$swal({
          title: 'Server error',
          text: String(response.data),
          icon: 'error',
        })
      } else {
        this.$swal({
          title: 'Network error',
          text: String(e),
          icon: 'error',
        })
      }
    } finally {
      this.settingsLoading = false
    }
  }

  @Watch('room.status')
  async LoadStats(): Promise<void> {
    if (!this.room || !this.room.running) return
    this.statsLoading = true

    try {
      const stats = await this.$store.dispatch('ROOMS_STATS', this.roomId)
      stats.members.sort(function (a: RoomMember, b: RoomMember) {
        const nameA = a.displayname?.toUpperCase() || ''
        const nameB = b.displayname?.toUpperCase() || ''
        if (nameA < nameB) return -1
        if (nameA > nameB) return 1
        return 0
      })
      this.stats = stats
      this.statsErr = ''
    } catch (e) {
      const response = (e as AxiosError).response
      if (response) {
        this.statsErr = `Server error: ${response.data}`
      } else {
        this.statsErr = `Network error: ${String(e)}`
      }
    } finally {
      this.statsLoading = false
    }
  }

  get allBrowserExtensions(): Record<string, string> {
    if (!this.settings?.browser_policy?.type) return {}

    const obj = {} as Record<string, string>
    for (const { value, text } of this.$store.state.browserPolicyExtensions) {
      const ext = value[this.settings.browser_policy.type]
      if (ext && ext.id) {
        obj[ext.id] = text
      }
    }

    return obj
  }

  BrowserExtensions(extensions: { id?: string }[]): string[] {
    return extensions
      .map(({ id }: { id?: string }) => id || '')
      .filter(Boolean)
      .map((id: string) => (id in this.allBrowserExtensions ? this.allBrowserExtensions[id] : id))
  }
}
</script>

<style scoped>
.room-info {
  display: flex;
  flex-direction: column;
  gap: 14px;
}
.room-info-section {
  padding: 12px 14px;
  border-radius: 8px;
  border: 1px solid rgba(255, 255, 255, 0.08);
  background: rgba(255, 255, 255, 0.025);
}
.room-info-section-title {
  font-size: 0.72rem;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.06em;
  color: rgba(255, 255, 255, 0.65);
  margin-bottom: 10px;
}
.room-info-access-rows {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.room-info-access-row {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
}
.room-info-access-label {
  flex: 0 0 54px;
  font-size: 0.85rem;
  font-weight: 500;
  color: rgba(255, 255, 255, 0.85);
}
.room-info-access-control {
  flex: 1 1 auto;
  min-width: 0;
}
.room-info-summary-grid {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(150px, 1fr));
  gap: 10px 16px;
}
.room-info-summary-item {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}
.room-info-summary-item--wide {
  grid-column: 1 / -1;
}
.room-info-field-label {
  font-size: 0.72rem;
  font-weight: 500;
  color: rgba(255, 255, 255, 0.55);
}
.room-info-field-value {
  font-size: 0.9rem;
  font-weight: 500;
}
.room-info-image {
  gap: 4px;
  min-width: 0;
}
.room-info-image-name {
  font-size: 0.86rem;
  font-family: monospace;
  min-width: 0;
}
.room-info-members-table {
  background: transparent !important;
}
.room-member-badges {
  gap: 6px;
}
.room-info-muted-note {
  font-size: 0.84rem;
  color: rgba(255, 255, 255, 0.6);
}
.room-info-technical {
  border-radius: 8px;
  border: 1px solid rgba(255, 255, 255, 0.08);
  overflow: hidden;
}
.room-info-technical-panel {
  background: rgba(255, 255, 255, 0.02) !important;
}
.room-info-technical-header {
  min-height: 40px !important;
}
.room-info-technical-body ::v-deep .v-expansion-panel-content__wrap {
  padding: 0 12px 12px;
}
.room-info-tech-sections {
  display: flex;
  flex-direction: column;
  gap: 12px;
}
.room-info-tech-group-title {
  font-size: 0.72rem;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.05em;
  color: rgba(255, 255, 255, 0.55);
  margin-bottom: 4px;
}
.room-info-kv-table {
  background: transparent !important;
}
.room-info-mono {
  font-family: monospace;
  font-size: 0.8rem;
}
.room-info ::v-deep td,
.room-info ::v-deep th {
  overflow-wrap: anywhere;
}
.room-info-kv-table ::v-deep th {
  width: 36%;
  font-weight: 500;
  color: rgba(255, 255, 255, 0.7);
}
@media (max-width: 599px) {
  .room-info-section {
    padding: 10px 12px;
  }
  .room-info-access-row {
    flex-direction: column;
    align-items: stretch;
    gap: 4px;
  }
  .room-info-access-label {
    flex: none;
    font-size: 0.78rem;
  }
  .room-info ::v-deep td,
  .room-info ::v-deep th {
    padding: 6px 8px !important;
  }
}
</style>
