<template>
  <div>
    <v-alert v-if="cloneSuccess" type="success" outlined dense role="status" class="text-break">{{ cloneSuccess }}</v-alert>
    <v-alert v-if="cloneRefreshError" type="warning" outlined dense role="alert">{{ cloneRefreshError }}</v-alert>
    <v-alert
      v-if="visiblePendingRequests.length"
      type="warning"
      border="left"
      colored-border
      elevation="2"
      class="pending-agent-banner mb-4"
      role="status"
    >
      <div class="pending-banner-header mb-2">
        <strong>
          {{ visiblePendingRequests.length }} pending Agent approval {{ visiblePendingRequests.length === 1 ? 'request' : 'requests' }}
        </strong>
      </div>
      <div class="pending-banner-list">
        <div
          v-for="req in visiblePendingRequests"
          :key="req.request_id"
          class="pending-banner-item"
        >
          <div class="pending-banner-info">
            <span class="agent-primary-name text-break">{{ req.label || '(unnamed agent)' }}</span>
            <v-chip x-small label outlined color="amber lighten-2" class="pending-room-chip">
              {{ req.room_name }}
            </v-chip>
            <span class="room-user-code" :aria-label="'Verification code ' + req.user_code">
              {{ req.user_code }}
            </span>
            <span class="text-caption grey--text text--lighten-1">
              {{ formatDuration(req.requested_ttl_seconds) }} · {{ req.requested_sliding ? 'Sliding' : 'Fixed' }}
              · Expires {{ formatTime(req.expires_at) }}
            </span>
          </div>
          <div class="pending-banner-actions">
            <v-btn
              small
              color="success"
              :loading="actingRequestId === req.request_id && actingRequestType === 'approve'"
              :disabled="agentBusy"
              :aria-label="'Approve ' + req.user_code + ' for ' + req.room_name"
              @click="ApprovePendingRequest(req)"
            >
              Approve
            </v-btn>
            <v-btn
              small
              outlined
              color="error"
              :loading="actingRequestId === req.request_id && actingRequestType === 'deny'"
              :disabled="agentBusy"
              :aria-label="'Deny ' + req.user_code + ' for ' + req.room_name"
              @click="DenyPendingRequest(req)"
            >
              Deny
            </v-btn>
            <v-btn
              small
              text
              color="amber lighten-2"
              :disabled="agentBusy"
              @click="OpenAgent(req.room_name)"
            >
              Review / Edit
            </v-btn>
          </div>
        </div>
      </div>
    </v-alert>
    <v-alert
      v-if="agentActionError"
      type="error"
      outlined
      dense
      dismissible
      role="alert"
      @input="agentActionError = ''"
    >
      {{ agentActionError }}
    </v-alert>
    <v-data-table :headers="headers" :items="rooms" item-key="id" :expanded="expandedRooms" class="room-list elevation-1" :loading="loading"
      loading-text="Loading... Please wait" hide-default-footer>
      <template v-slot:[`item.url`]="{ item }">
        <v-tooltip bottom open-delay="300">
          <template v-slot:activator="{ on, attrs }">
            <v-btn v-bind="attrs" v-on="on" @click="roomId = item.id; dialog = true" color="blue" small class="mr-2">
              <v-icon small>mdi-information-outline</v-icon></v-btn>
          </template>
          <span>View more information</span>
        </v-tooltip>
        <v-tooltip bottom open-delay="300">
          <template v-slot:activator="{ on, attrs }">
            <v-btn v-bind="attrs" v-on="on" :disabled="!item.running" :href="item.url" target="_blank" small> <v-icon
                small>mdi-open-in-new</v-icon></v-btn>
          </template>
          <span>Link to deployment</span>
        </v-tooltip>
      </template>
      <template v-slot:[`item.name`]="{ item }">
        <div class="room-name">
          <div class="room-title">{{ item.name }}</div>
          <v-tooltip v-if="item.profile_id" bottom open-delay="300">
            <template v-slot:activator="{ on, attrs }">
              <v-chip v-bind="attrs" v-on="on" small label outlined color="teal lighten-2" class="room-profile" :aria-label="'Browser profile: ' + item.profile_name">
                <v-icon left small>mdi-account-circle-outline</v-icon>
                <span class="room-profile-name">{{ item.profile_name }}</span>
              </v-chip>
            </template>
            <span class="room-profile-tooltip">{{ item.profile_name }} ({{ item.profile_id }})</span>
          </v-tooltip>
        </div>
      </template>
      <template v-slot:[`item.neko_image`]="{ item }">
        <div class="room-image d-flex align-center">
          <RoomActionBtn action="recreate" :roomId="item.id" />
          <v-tooltip bottom open-delay="300" :disabled="!item.neko_image">
            <template v-slot:activator="{ on, attrs }">
              <div v-bind="attrs" v-on="on" class="room-image-label ml-2" :aria-label="item.neko_image ? 'Neko image: ' + item.neko_image : undefined">
                <div class="room-image-name">{{ formatImage(item.neko_image).name }}</div>
                <div v-if="formatImage(item.neko_image).digest" class="room-image-digest">{{ formatImage(item.neko_image).digest }}</div>
              </div>
            </template>
            <span class="room-image-tooltip">{{ item.neko_image }}</span>
          </v-tooltip>
          <v-tooltip bottom open-delay="300" v-if="item.is_outdated">
            <template v-slot:activator="{ on, attrs }">
              <v-icon v-bind="attrs" v-on="on" class="ml-1 flex-shrink-0" color="warning">mdi-update</v-icon>
            </template>
            <div class="text-center">This image is outdated. <br> Recreate room to update it.</div>
          </v-tooltip>
        </div>
      </template>
      <template v-slot:[`item.max_connections`]="{ item }">
        <span v-if="item.max_connections > 0">{{ item.max_connections }}</span>
        <i v-else>uses mux</i>
      </template>
      <template v-slot:[`item.status`]="{ item }">
        <v-chip :color="item.running ? (item.status.includes('unhealthy') ? 'warning' : 'green') : 'red'" dark small> {{
          item.status }} </v-chip>
      </template>
      <template v-slot:[`item.created`]="{ item }">
        {{ item.created | timeago }}
      </template>
      <template v-slot:[`item.actions`]="{ item }">
        <div class="room-actions" :class="{ 'room-actions--compact': !$store.state.roomsConfig.uses_mux }">
          <RoomActionBtn action="start" :roomId="item.id" :disabled="item.running" />
          <RoomActionBtn action="stop" :roomId="item.id" :disabled="!item.running && !item.paused" />
          <RoomActionBtn action="pause" :roomId="item.id" :disabled="!item.running" />
          <RoomActionBtn action="restart" :roomId="item.id" :disabled="!item.running" />
          <v-tooltip bottom open-delay="300">
            <template v-slot:activator="{ on, attrs }">
              <v-btn v-bind="attrs" v-on="on" icon color="primary" :disabled="!item.id || !item.name"
                :aria-label="'Clone deployment ' + item.name"
                @click="OpenClone(item)"><v-icon>mdi-content-copy</v-icon></v-btn>
            </template>
            <span>Clone deployment</span>
          </v-tooltip>
        </div>
      </template>
      <template v-slot:[`item.agent`]="{ item }">
        <v-btn
          small
          :outlined="pendingCountForRoom(item.name) === 0"
          :color="pendingCountForRoom(item.name) > 0 ? 'warning' : 'primary'"
          :class="{ 'agent-btn--pending': pendingCountForRoom(item.name) > 0 }"
          :disabled="!item.name"
          @click="agentRoomName = item.name"
        >
          <v-badge
            :value="pendingCountForRoom(item.name) > 0"
            :content="pendingCountForRoom(item.name)"
            color="error"
            inline
            class="mr-1"
          >
            <v-icon small :left="pendingCountForRoom(item.name) === 0">mdi-robot-outline</v-icon>
          </v-badge>
          Agent
          <span
            v-if="activeKeyCountForRoom(item.name) > 0 && pendingCountForRoom(item.name) === 0"
            class="agent-key-count ml-1"
          >
            ({{ activeKeyCountForRoom(item.name) }})
          </span>
        </v-btn>
      </template>
      <template v-slot:[`item.destroy`]="{ item }">
        <RoomActionBtn action="remove" :roomId="item.id" />
      </template>
      <template v-slot:expanded-item="{ headers: tableHeaders, item }">
        <td :colspan="tableHeaders.length" class="room-agent-subrow pa-0">
          <div
            class="room-agent-panel"
            :class="{ 'room-agent-panel--pending': pendingRequestsForRoom(item.name).length > 0 }"
          >
            <div v-if="pendingRequestsForRoom(item.name).length" class="room-agent-section">
              <div class="room-agent-section-label room-agent-section-label--pending">
                <v-icon x-small color="amber lighten-1" class="mr-1">mdi-bell-ring-outline</v-icon>
                Pending Agent approvals ({{ pendingRequestsForRoom(item.name).length }})
              </div>
              <div
                v-for="req in pendingRequestsForRoom(item.name)"
                :key="req.request_id"
                class="room-pending-item"
              >
                <div class="room-pending-info">
                  <div class="agent-primary-name text-break">{{ req.label || '(unnamed agent)' }}</div>
                  <div class="room-pending-meta">
                    <span class="room-user-code" :aria-label="'Verification code ' + req.user_code">
                      {{ req.user_code }}
                    </span>
                    <span class="text-caption grey--text text--lighten-1">
                      Requested: {{ formatDuration(req.requested_ttl_seconds) }} · {{ req.requested_sliding ? 'Sliding' : 'Fixed' }}
                      · Expires {{ formatTime(req.expires_at) }}
                    </span>
                  </div>
                </div>
                <div class="room-pending-actions">
                  <v-btn
                    small
                    color="success"
                    :loading="actingRequestId === req.request_id && actingRequestType === 'approve'"
                    :disabled="agentBusy"
                    :aria-label="'Approve ' + req.user_code"
                    @click="ApprovePendingRequest(req)"
                  >
                    Approve
                  </v-btn>
                  <v-btn
                    small
                    outlined
                    color="error"
                    :loading="actingRequestId === req.request_id && actingRequestType === 'deny'"
                    :disabled="agentBusy"
                    :aria-label="'Deny ' + req.user_code"
                    @click="DenyPendingRequest(req)"
                  >
                    Deny
                  </v-btn>
                  <v-btn
                    small
                    text
                    color="amber lighten-2"
                    :disabled="agentBusy"
                    @click="OpenAgent(item.name)"
                  >
                    Review / Edit
                  </v-btn>
                </div>
              </div>
            </div>

            <div v-if="activeKeysForRoom(item.name).length" class="room-agent-section">
              <div class="room-agent-section-label">
                <v-icon x-small color="teal lighten-2" class="mr-1">mdi-key-variant</v-icon>
                Active Agent keys ({{ activeKeysForRoom(item.name).length }})
              </div>
              <div
                v-for="key in activeKeysForRoom(item.name)"
                :key="key.key_id"
                class="room-key-item"
              >
                <div class="room-key-info">
                  <div class="agent-primary-name text-break">{{ key.label || 'Unnamed' }}</div>
                  <div class="room-key-stats text-caption grey--text text--lighten-1">
                    <span class="room-key-stat room-key-stat--accesses">
                      {{ key.access_count || 0 }} {{ (key.access_count || 0) === 1 ? 'access' : 'accesses' }}
                    </span>
                    <span class="room-key-stat">
                      {{ key.active_connections }} {{ key.active_connections === 1 ? 'connection' : 'connections' }}
                    </span>
                    <span class="room-key-stat">
                      Last active: {{ key.last_used_at ? formatTime(key.last_used_at) : 'Never' }}
                    </span>
                    <span class="room-key-stat">
                      Expires: {{ formatTime(key.expires_at) }}
                    </span>
                  </div>
                </div>
                <div class="room-key-controls">
                  <v-select
                    :value="key.ttl_seconds"
                    :items="ttlOptionsFor(key.ttl_seconds)"
                    outlined
                    dense
                    hide-details
                    class="room-key-ttl-select"
                    :loading="updatingKeyId === key.key_id"
                    :disabled="agentBusy"
                    :aria-label="'TTL for ' + (key.label || 'Unnamed key')"
                    @change="UpdateAgentKey(key, { ttl_seconds: $event })"
                  />
                  <v-switch
                    :input-value="key.sliding"
                    label="Sliding"
                    dense
                    hide-details
                    class="room-key-sliding-switch ma-0 pa-0"
                    :disabled="agentBusy"
                    :aria-label="'Sliding renewal for ' + (key.label || 'Unnamed key')"
                    @change="UpdateAgentKey(key, { sliding: Boolean($event) })"
                  />
                  <v-btn
                    small
                    text
                    color="error"
                    :loading="revokingKeyId === key.key_id"
                    :disabled="agentBusy"
                    :aria-label="'Revoke ' + (key.label || 'Unnamed key')"
                    @click="RevokeAgentKey(key)"
                  >
                    Revoke
                  </v-btn>
                </div>
              </div>
            </div>
          </div>
        </td>
      </template>
    </v-data-table>

    <div
      v-if="agentOverviewLoaded && visibleActiveKeys.length === 0"
      class="agent-keys-empty-bar mt-3"
      role="status"
    >
      <div class="agent-keys-empty-header">
        <v-icon x-small color="teal lighten-2" class="mr-1">mdi-key-variant</v-icon>
        <span>Active Agent keys (0)</span>
      </div>
      <span class="agent-keys-empty-hint text-caption grey--text text--lighten-1">
        Approved temporary keys appear automatically under their room. Restarting Manager clears temporary keys.
      </span>
    </div>

    <AgentAccess v-if="agentRoomName" :key="agentRoomName" :roomName="agentRoomName" @close="onAgentDialogClose" @changed="LoadAgentOverview(true)" />

    <v-dialog :value="!!cloneSource" :persistent="cloneLoading" max-width="480px"
      aria-labelledby="room-clone-title" @input="onCloneDialogInput">
      <v-card v-if="cloneSource" :aria-busy="cloneLoading">
        <v-card-title id="room-clone-title" class="headline">Clone deployment</v-card-title>
        <v-form ref="cloneForm" @submit.prevent="Clone">
          <v-card-text>
            <p class="text-break">Source deployment: {{ cloneSource.name }}</p>
            <p>Fork an independent durable profile, copy deployment settings and start the new deployment.</p>
            <v-text-field v-model="cloneName" label="New deployment name" :rules="cloneNameRules"
              :disabled="cloneLoading" autofocus autocomplete="off" @focus="selectCloneName" @input="cloneError = ''" />
            <v-alert v-if="cloneError" type="error" outlined dense role="alert">{{ cloneError }}</v-alert>
            <v-progress-linear v-if="cloneLoading" indeterminate aria-label="Cloning and starting deployment" />
          </v-card-text>
          <v-card-actions class="flex-wrap justify-end">
            <v-btn text :disabled="cloneLoading" @click="CloseClone">Cancel</v-btn>
            <v-btn type="submit" color="primary" :loading="cloneLoading" :disabled="cloneLoading">Clone and start</v-btn>
          </v-card-actions>
        </v-form>
      </v-card>
    </v-dialog>

    <v-dialog v-model="dialog" max-width="920px">
      <v-card>
        <v-card-title class="headline">
          Room information
        </v-card-title>
        <v-card-text>
          <RoomInfo v-if="dialog" :roomId="roomId" />
        </v-card-text>
        <v-card-actions>
          <v-spacer></v-spacer>
          <v-btn color="grey" text @click="dialog = false">
            Close
          </v-btn>
        </v-card-actions>
      </v-card>
    </v-dialog>
  </div>
</template>

<script lang="ts">
import { Vue, Component, Prop, Watch } from 'vue-property-decorator'
import axios from 'axios'
import { RoomEntry } from '@/api'
import {
  AgentApprovalRequest,
  AgentKey,
  UpdateAgentKeyPayload,
  agentErrorMessage,
  approveAgentRequest,
  denyAgentRequest,
  listAllAgentKeys,
  listAllAgentRequests,
  revokeAgentKey,
  updateAgentKey,
} from '@/api/agent'
import { roomNameRules } from '@/utils/room-name'
import { formatNekoImage } from '@/utils/neko-image'
import RoomInfo from '@/components/RoomInfo.vue'
import RoomActionBtn from '@/components/RoomActionBtn.vue'
import AgentAccess from '@/components/AgentAccess.vue'

const AGENT_POLL_INTERVAL_MS = 2500

interface TTLPresetOption {
  text: string;
  value: number;
}

@Component({
  components: {
    RoomInfo,
    RoomActionBtn,
    AgentAccess,
  }
})
export default class RoomsList extends Vue {
  @Prop(Boolean) readonly loading!: boolean
  @Prop({ type: Boolean, default: false }) readonly showImageColumn!: boolean

  public dialog = false
  public roomId = ''
  public agentRoomName = ''
  public pendingAgentRequests: AgentApprovalRequest[] = []
  public activeAgentKeys: AgentKey[] = []
  public agentOverviewLoaded = false
  public agentActionError = ''
  public actingRequestId = ''
  public actingRequestType: '' | 'approve' | 'deny' = ''
  public updatingKeyId = ''
  public revokingKeyId = ''
  public ttlPresets: TTLPresetOption[] = [
    { text: '15m', value: 900 },
    { text: '1h', value: 3600 },
    { text: '8h', value: 28800 },
    { text: '24h', value: 86400 },
    { text: '7d', value: 604800 },
  ]
  public roomLoading = [] as Array<string>
  public cloneSource: RoomEntry | null = null
  public cloneName = ''
  public cloneLoading = false
  public cloneError = ''
  public cloneSuccess = ''
  public cloneRefreshError = ''
  public cloneNameRules = [
    (value: string) => !!value || 'Enter a new deployment name.',
    ...roomNameRules,
  ]

  private agentRequestsSeq = 0
  private agentKeysSeq = 0
  private agentPollTimer: ReturnType<typeof setInterval> | null = null
  private agentAuthPaused = false
  private deepLinkConsumed = false
  private destroyed = false

  get agentBusy(): boolean {
    return this.actingRequestId !== '' || this.updatingKeyId !== '' || this.revokingKeyId !== ''
  }

  get roomNamesSet(): Set<string> {
    const names = new Set<string>()
    for (const room of this.rooms) {
      if (room && room.name) names.add(room.name)
    }
    return names
  }

  get visiblePendingRequests(): AgentApprovalRequest[] {
    const names = this.roomNamesSet
    return this.pendingAgentRequests.filter(req => names.has(req.room_name))
  }

  get visibleActiveKeys(): AgentKey[] {
    const names = this.roomNamesSet
    return this.activeAgentKeys.filter(key => names.has(key.room_name))
  }

  get expandedRooms(): RoomEntry[] {
    return this.rooms.filter(
      (room: RoomEntry) => Boolean(room && room.name) && (
        this.pendingRequestsForRoom(room.name).length > 0 || this.activeKeysForRoom(room.name).length > 0
      ),
    )
  }

  pendingRequestsForRoom(roomName?: string): AgentApprovalRequest[] {
    if (!roomName) return []
    return this.pendingAgentRequests.filter(req => req.room_name === roomName)
  }

  pendingCountForRoom(roomName?: string): number {
    return this.pendingRequestsForRoom(roomName).length
  }

  activeKeysForRoom(roomName?: string): AgentKey[] {
    if (!roomName) return []
    return this.activeAgentKeys.filter(key => key.room_name === roomName)
  }

  activeKeyCountForRoom(roomName?: string): number {
    return this.activeKeysForRoom(roomName).length
  }

  OpenAgent(roomName: string): void {
    if (!roomName) return
    this.agentRoomName = roomName
  }

  onAgentDialogClose(): void {
    this.agentRoomName = ''
    void this.LoadAgentOverview(true)
  }

  formatTime(value: string): string {
    const date = new Date(value)
    return Number.isNaN(date.getTime()) ? value : date.toLocaleString()
  }

  formatDuration(seconds?: number): string {
    const value = seconds && Number.isFinite(seconds) && seconds > 0 ? seconds : 3600
    if (value % 86400 === 0) return `${value / 86400}d`
    if (value % 3600 === 0) return `${value / 3600}h`
    if (value % 60 === 0) return `${value / 60}m`
    return `${value}s`
  }

  ttlOptionsFor(currentTtl: number): TTLPresetOption[] {
    if (!Number.isFinite(currentTtl) || currentTtl <= 0 || this.ttlPresets.some(p => p.value === currentTtl)) {
      return this.ttlPresets
    }
    return [...this.ttlPresets, { text: this.formatDuration(currentTtl), value: currentTtl }]
      .sort((a, b) => a.value - b.value)
  }

  private isUnauthorizedError(error: unknown): boolean {
    return axios.isAxiosError(error) && error.response?.status === 401
  }

  private pauseAgentPolling(): void {
    this.agentAuthPaused = true
    if (this.agentPollTimer !== null) {
      clearInterval(this.agentPollTimer)
      this.agentPollTimer = null
    }
  }

  async LoadAgentOverview(silent = false): Promise<void> {
    if (this.destroyed || this.agentAuthPaused) return
    const reqSeq = ++this.agentRequestsSeq
    const keySeq = ++this.agentKeysSeq
    await Promise.all([
      listAllAgentRequests()
        .then(items => {
          if (!this.destroyed && reqSeq === this.agentRequestsSeq) {
            this.pendingAgentRequests = items
          }
        })
        .catch((error: unknown) => {
          if (this.isUnauthorizedError(error)) {
            this.pauseAgentPolling()
          } else if (!silent && !this.destroyed && reqSeq === this.agentRequestsSeq) {
            this.agentActionError = 'Could not load pending Agent requests: ' + agentErrorMessage(error)
          }
        }),
      listAllAgentKeys()
        .then(items => {
          if (!this.destroyed && keySeq === this.agentKeysSeq) {
            this.activeAgentKeys = items
            this.agentOverviewLoaded = true
          }
        })
        .catch((error: unknown) => {
          if (this.isUnauthorizedError(error)) {
            this.pauseAgentPolling()
          } else if (!silent && !this.destroyed && keySeq === this.agentKeysSeq) {
            this.agentActionError = 'Could not load active Agent keys: ' + agentErrorMessage(error)
          }
        }),
    ])
  }

  async ApprovePendingRequest(req: AgentApprovalRequest): Promise<void> {
    if (this.agentBusy) return
    this.actingRequestId = req.request_id
    this.actingRequestType = 'approve'
    this.agentActionError = ''
    try {
      const createdKey = await approveAgentRequest(req.room_name, req.request_id, {
        ttl_seconds: req.requested_ttl_seconds || 3600,
        sliding: Boolean(req.requested_sliding),
      })
      if (!this.destroyed) {
        this.pendingAgentRequests = this.pendingAgentRequests.filter(item => item.request_id !== req.request_id)
        if (createdKey && createdKey.key_id) {
          this.agentKeysSeq++
          const existingIndex = this.activeAgentKeys.findIndex(item => item.key_id === createdKey.key_id)
          this.activeAgentKeys = existingIndex >= 0
            ? this.activeAgentKeys.map(item => (item.key_id === createdKey.key_id ? createdKey : item))
            : [...this.activeAgentKeys, createdKey]
          this.agentOverviewLoaded = true
        }
        void this.LoadAgentOverview(true)
      }
    } catch (error) {
      if (!this.destroyed) {
        this.agentActionError = 'Could not approve request: ' + agentErrorMessage(error)
      }
    } finally {
      if (!this.destroyed) {
        this.actingRequestId = ''
        this.actingRequestType = ''
      }
    }
  }

  async DenyPendingRequest(req: AgentApprovalRequest): Promise<void> {
    if (this.agentBusy) return
    this.actingRequestId = req.request_id
    this.actingRequestType = 'deny'
    this.agentActionError = ''
    try {
      await denyAgentRequest(req.room_name, req.request_id)
      if (!this.destroyed) {
        this.pendingAgentRequests = this.pendingAgentRequests.filter(item => item.request_id !== req.request_id)
        void this.LoadAgentOverview(true)
      }
    } catch (error) {
      if (!this.destroyed) {
        this.agentActionError = 'Could not deny request: ' + agentErrorMessage(error)
      }
    } finally {
      if (!this.destroyed) {
        this.actingRequestId = ''
        this.actingRequestType = ''
      }
    }
  }

  async UpdateAgentKey(key: AgentKey, payload: UpdateAgentKeyPayload): Promise<void> {
    if (this.agentBusy) return
    const sameTtl = payload.ttl_seconds === undefined || payload.ttl_seconds === key.ttl_seconds
    const sameSliding = payload.sliding === undefined || payload.sliding === key.sliding
    if (sameTtl && sameSliding) return
    this.updatingKeyId = key.key_id
    this.agentActionError = ''
    try {
      const updated = await updateAgentKey(key.room_name, key.key_id, payload)
      if (!this.destroyed) {
        this.agentKeysSeq++
        this.activeAgentKeys = this.activeAgentKeys.map(item => (item.key_id === key.key_id ? updated : item))
      }
    } catch (error) {
      if (!this.destroyed) {
        this.agentActionError = 'Could not update key: ' + agentErrorMessage(error)
        this.$forceUpdate()
      }
    } finally {
      if (!this.destroyed) this.updatingKeyId = ''
    }
  }

  async RevokeAgentKey(key: AgentKey): Promise<void> {
    if (this.agentBusy) return
    this.revokingKeyId = key.key_id
    this.agentActionError = ''
    try {
      await revokeAgentKey(key.room_name, key.key_id)
      if (!this.destroyed) {
        this.activeAgentKeys = this.activeAgentKeys.filter(item => item.key_id !== key.key_id)
        void this.LoadAgentOverview(true)
      }
    } catch (error) {
      if (!this.destroyed) {
        this.agentActionError = 'Could not revoke key: ' + agentErrorMessage(error)
      }
    } finally {
      if (!this.destroyed) this.revokingKeyId = ''
    }
  }

  private tryConsumeAgentDeepLink(items: RoomEntry[]): void {
    if (this.deepLinkConsumed || typeof window === 'undefined' || !window.location) return
    const target = new URLSearchParams(window.location.search).get('agent')
    if (!target) {
      this.deepLinkConsumed = true
      return
    }
    const matched = items.find(room => room && room.name === target)
    if (matched && matched.name) {
      this.agentRoomName = matched.name
      this.deepLinkConsumed = true
    }
  }

  @Watch('rooms', { immediate: true })
  onRoomsChanged(items: RoomEntry[]): void {
    if (Array.isArray(items) && items.length > 0) {
      this.tryConsumeAgentDeepLink(items)
    }
  }

  mounted(): void {
    this.tryConsumeAgentDeepLink(this.rooms)
    void this.LoadAgentOverview(true)
    this.agentPollTimer = setInterval(() => {
      if (!this.destroyed && !this.agentAuthPaused) {
        void this.LoadAgentOverview(true)
      }
    }, AGENT_POLL_INTERVAL_MS)
  }

  beforeDestroy(): void {
    this.destroyed = true
    if (this.agentPollTimer !== null) {
      clearInterval(this.agentPollTimer)
      this.agentPollTimer = null
    }
  }

  OpenClone(room: RoomEntry): void {
    if (this.cloneLoading || !room.id || !room.name) return
    this.cloneSource = room
    this.cloneName = room.name + '-copy'
    this.cloneError = ''
    this.cloneSuccess = ''
    this.cloneRefreshError = ''
  }

  selectCloneName(event: FocusEvent): void {
    (event.target as HTMLInputElement).select()
  }

  onCloneDialogInput(open: boolean): void {
    if (!open) this.CloseClone()
  }

  CloseClone(): void {
    // A POST already in flight is not cancellable; closing must not imply rollback.
    if (this.cloneLoading) return
    this.cloneSource = null
    this.cloneName = ''
    this.cloneError = ''
  }

  async Clone(): Promise<void> {
    if (this.cloneLoading || !this.cloneSource) return
    const form = this.$refs.cloneForm as Vue & { validate: () => boolean }
    if (!form.validate()) return
    const roomId = this.cloneSource.id
    const name = this.cloneName
    this.cloneLoading = true
    this.cloneError = ''
    try {
      await this.$store.dispatch('ROOMS_CLONE', { roomId, name })
      this.cloneSuccess = `Deployment "${name}" was created and started. Check its readiness in the list.`
      this.cloneSource = null
      this.cloneName = ''
      try {
        await this.$store.dispatch('ROOMS_LOAD')
      } catch {
        // Creation has committed. A refresh failure must never invite another clone POST.
        this.cloneRefreshError = 'Deployment created, but list refresh failed. Refresh the list manually; do not clone again.'
      }
    } catch (error) {
      if (axios.isAxiosError(error) && error.response) {
        const { status, data } = error.response
        const detail = typeof data === 'string' ? data.trim() :
          (typeof data?.message === 'string' ? data.message : typeof data?.error === 'string' ? data.error : '')
        this.cloneError = status === 409 ? 'A deployment with this name already exists. Choose another name. (HTTP 409)' :
          `Clone failed (HTTP ${status})${detail ? ': ' + detail : '. Please retry.'}`
      } else {
        this.cloneError = 'Network request failed; clone outcome is unconfirmed. Refresh the deployment list before retrying.'
      }
    } finally {
      this.cloneLoading = false
    }
  }

  get headers() {
    return [
      {
        text: 'Deployment',
        value: 'url',
        sortable: false,
      },
      { text: 'Name', value: 'name' },
      // when using mux we don't have max connections
      ...(!this.$store.state.roomsConfig.uses_mux ? [
        { text: 'Max connections', value: 'max_connections' }
      ] : []),
      ...(this.showImageColumn ? [
        { text: 'Neko image', value: 'neko_image' }
      ] : []),
      { text: 'Status', value: 'status' },
      { text: 'Created', value: 'created' },
      {
        text: 'Actions',
        value: 'actions',
        sortable: false,
      },
      { text: 'Agent', value: 'agent', sortable: false },
      {
        text: 'Destroy',
        value: 'destroy',
        align: 'end',
        sortable: false,
      },
    ]
  }

  get rooms() {
    return this.$store.state.rooms
  }

  formatImage(image?: string) {
    return formatNekoImage(image)
  }

  async Reload(roomId: string) {
    Vue.set(this, 'roomLoading', [roomId, ...this.roomLoading])

    try {
      await this.$store.dispatch('ROOMS_GET', roomId)
    } finally {
      const roomLoading = this.roomLoading.filter((id: string) => id != roomId)
      Vue.set(this, 'roomLoading', roomLoading)
    }
  }
}
</script>

<style scoped>
/* Anchor slot selectors to .room-list so Vue 2 dynamic mobile/desktop table resizes keep styles. */
.room-list ::v-deep .room-name {
  width: 12rem;
  min-width: 10rem;
  max-width: 14rem;
  overflow-wrap: anywhere;
}
.room-list ::v-deep .room-title { font-weight: 600; line-height: 1.4; }
.room-list ::v-deep .room-profile { max-width: 100%; margin-top: 5px; }
.room-profile-tooltip { display: block; max-width: min(400px, calc(100vw - 48px)); white-space: normal; overflow-wrap: anywhere; }
.room-list ::v-deep .room-profile .v-chip__content { min-width: 0; max-width: 100%; }
.room-list ::v-deep .room-profile-name { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.room-list ::v-deep .room-image {
  min-width: 0;
  max-width: min(13.5rem, 100%);
}
.room-list ::v-deep .room-image-label {
  min-width: 0;
  flex: 1 1 auto;
  overflow: hidden;
  text-align: left;
  cursor: default;
}
.room-list ::v-deep .room-image-name {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  line-height: 1.3;
}
.room-list ::v-deep .room-image-digest {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  font-family: monospace;
  font-size: 0.75rem;
  line-height: 1.25;
  opacity: 0.72;
}
.room-image-tooltip {
  display: block;
  max-width: min(440px, calc(100vw - 48px));
  white-space: normal;
  overflow-wrap: anywhere;
}
.room-list ::v-deep .room-actions {
  white-space: nowrap;
}
.room-list.v-data-table--mobile {
  background-color: transparent !important;
  box-shadow: none !important;
}
.room-list.v-data-table--mobile ::v-deep thead th {
  border-bottom: none !important;
  padding-bottom: 8px;
}
.room-list.v-data-table--mobile ::v-deep tbody {
  gap: 12px;
}
.room-list.v-data-table--mobile ::v-deep tr.v-data-table__mobile-table-row {
  display: block;
  background-color: #1e1e1e;
  border: 1px solid rgba(255, 255, 255, 0.14);
  border-radius: 8px;
  overflow: hidden;
}
.room-list.v-data-table--mobile ::v-deep tr.v-data-table__mobile-table-row:hover {
  background-color: #242424 !important;
}
.room-list.v-data-table--mobile ::v-deep td.v-data-table__mobile-row {
  padding: 6px 14px;
  border-bottom: 1px solid rgba(255, 255, 255, 0.06) !important;
}
.room-list.v-data-table--mobile ::v-deep td.v-data-table__mobile-row:last-child {
  border-bottom: none !important;
}
.room-list.v-data-table--mobile ::v-deep .v-data-table__mobile-row__header {
  flex-shrink: 0;
  margin-right: 12px;
  padding-right: 0;
}
.room-list.v-data-table--mobile ::v-deep .v-data-table__mobile-row__cell {
  min-width: 0;
}
@media (max-width: 599px) {
  .room-list ::v-deep .room-name {
    width: auto;
    min-width: 0;
    max-width: 100%;
  }
  .room-list ::v-deep .room-actions {
    display: flex;
    flex-wrap: wrap;
    justify-content: flex-end;
    align-items: center;
    white-space: normal;
  }
}
@media (min-width: 600px) {
  .room-list ::v-deep .room-image {
    min-width: 9.5rem;
  }
  /* The optional connections column needs a narrower action cell, not smaller targets. */
  .room-list ::v-deep .room-actions--compact {
    display: grid;
    grid-template-columns: repeat(3, 36px);
    row-gap: 4px;
    width: max-content;
  }
}
.pending-agent-banner {
  background-color: rgba(255, 193, 7, 0.1) !important;
}
.pending-banner-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.pending-banner-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 10px;
  padding: 8px 10px;
  border-radius: 6px;
  background: rgba(255, 193, 7, 0.1);
  border: 1px solid rgba(255, 193, 7, 0.35);
}
.pending-banner-info {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  min-width: 0;
  flex: 1 1 auto;
}
.pending-banner-actions {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  flex-shrink: 0;
}
.agent-primary-name {
  font-size: 0.98rem;
  font-weight: 700;
  line-height: 1.3;
}
.agent-key-count {
  font-size: 0.78rem;
  opacity: 0.85;
}
.room-user-code {
  display: inline-block;
  padding: 2px 8px;
  border-radius: 4px;
  border: 1px solid rgba(255, 193, 7, 0.55);
  background: rgba(255, 193, 7, 0.16);
  color: #ffd54f;
  font-family: monospace;
  font-size: 0.9rem;
  font-weight: 700;
  letter-spacing: 0.06em;
  white-space: nowrap;
}
.room-list ::v-deep td.room-agent-subrow {
  background: rgba(255, 255, 255, 0.025);
  border-bottom: 1px solid rgba(255, 255, 255, 0.1) !important;
}
.room-agent-panel {
  padding: 10px 16px 12px 24px;
  border-left: 3px solid rgba(77, 182, 172, 0.55);
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.room-agent-panel--pending {
  border-left-color: rgba(255, 193, 7, 0.65);
}
.agent-keys-empty-bar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px 12px;
  padding: 8px 14px;
  border-radius: 6px;
  border: 1px dashed rgba(255, 255, 255, 0.14);
  background: rgba(255, 255, 255, 0.02);
}
.agent-keys-empty-header {
  display: inline-flex;
  align-items: center;
  font-size: 0.78rem;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.04em;
  color: #80cbc4;
}
.room-agent-section {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.room-agent-section-label {
  display: flex;
  align-items: center;
  font-size: 0.75rem;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.04em;
  opacity: 0.85;
}
.room-agent-section-label--pending {
  color: #ffd54f;
  opacity: 1;
}
.room-pending-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 10px;
  padding: 10px 12px;
  border-radius: 6px;
  border: 1px solid rgba(255, 193, 7, 0.45);
  background: rgba(255, 193, 7, 0.1);
}
.room-pending-info {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
  flex: 1 1 240px;
}
.room-pending-meta {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
}
.room-pending-actions {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  flex-shrink: 0;
}
.room-key-item {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 10px;
  padding: 8px 12px;
  border-radius: 6px;
  border: 1px solid rgba(255, 255, 255, 0.1);
  background: rgba(255, 255, 255, 0.03);
}
.room-key-info {
  display: flex;
  flex-direction: column;
  gap: 4px;
  min-width: 0;
  flex: 1 1 240px;
}
.room-key-stats {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 10px;
}
.room-key-stat--accesses {
  color: #80cbc4;
  font-weight: 600;
}
.room-key-controls {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 10px;
  flex-shrink: 0;
}
.room-key-ttl-select {
  max-width: 108px;
  min-width: 92px;
}
.room-key-sliding-switch {
  flex: 0 0 auto;
}
.room-list.v-data-table--mobile ::v-deep tr.v-data-table__mobile-table-row.v-data-table__expanded__row {
  border-radius: 8px 8px 0 0;
}
.room-list.v-data-table--mobile ::v-deep tr.v-data-table__expanded__content {
  display: block;
  margin-top: -12px;
  border: 1px solid rgba(255, 255, 255, 0.14);
  border-top: none;
  border-radius: 0 0 8px 8px;
  overflow: hidden;
  background-color: #1a1a1a;
}
.room-list.v-data-table--mobile ::v-deep td.room-agent-subrow {
  display: block;
  width: 100%;
  height: auto !important;
  border-bottom: none !important;
}
.room-list.v-data-table--mobile .room-agent-panel {
  padding: 10px 12px;
}
</style>
