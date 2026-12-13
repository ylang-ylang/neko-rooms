<template>
  <v-dialog :value="true" :persistent="busy" max-width="860px" @input="onDialogInput">
    <v-card>
      <v-card-title class="headline text-break">Agent · {{ roomName }}</v-card-title>
      <v-card-text>
        <v-alert type="info" outlined dense class="mb-4">
          Zero keys in chat: paste this short prompt to your Agent, wait for its verification code below, and tap Approve. Approved keys persist across Manager restarts until expired or revoked.
        </v-alert>

        <section class="mb-5" aria-label="Agent instructions">
          <div class="d-flex align-center flex-wrap mb-2">
            <h3 class="text-subtitle-1">1. Copy Agent instructions</h3>
            <v-spacer />
            <v-btn v-if="promptError" text small :loading="promptLoading" @click="LoadPrompt">Retry</v-btn>
          </div>
          <v-progress-linear v-if="promptLoading" indeterminate aria-label="Loading Agent instructions" class="mb-2" />
          <v-alert v-if="promptError" type="error" outlined dense role="alert">{{ promptError }}</v-alert>
          <textarea
            id="agent-prompt"
            ref="prompt"
            class="agent-prompt"
            :value="promptText"
            readonly
            rows="5"
            spellcheck="false"
            aria-label="Short zero-secret Agent instructions"
          />
          <v-btn
            class="copy-prompt-btn my-3"
            color="primary"
            :disabled="!promptText || promptLoading"
            @click="CopyPrompt"
          >
            <v-icon left small>mdi-content-copy</v-icon>
            Copy Agent instructions
          </v-btn>
          <v-alert v-if="copyStatus === 'copied'" type="success" outlined dense role="status">
            Instructions copied. Paste them into your Agent and wait for its verification code below.
          </v-alert>
          <v-alert v-else-if="copyStatus === 'manual'" type="warning" outlined dense role="status">
            Automatic copy failed. The instructions are selected. Press Ctrl+C (Mac: ⌘C), or copy using the system menu.
          </v-alert>
        </section>

        <section class="mb-5" aria-label="Pending approval requests">
          <div class="d-flex align-center flex-wrap mb-2">
            <h3 class="text-subtitle-1">2. Pending approvals</h3>
            <v-chip v-if="requests.length" x-small color="amber darken-2" dark class="ml-2">
              {{ requests.length }}
            </v-chip>
            <v-spacer />
            <v-btn text small :loading="requestsLoading" :disabled="busy" @click="LoadRequests(false)">Refresh</v-btn>
          </div>
          <v-alert v-if="requestsError" type="error" outlined dense role="alert">{{ requestsError }}</v-alert>
          <v-alert v-if="actionError" type="error" outlined dense role="alert">{{ actionError }}</v-alert>
          <div v-if="requests.length" class="pending-requests-list">
            <v-sheet
              v-for="req in requests"
              :key="req.request_id"
              outlined
              rounded
              class="pending-request-card pa-3 mb-2"
            >
              <div class="pending-request-main">
                <div class="pending-request-info">
                  <div class="pending-request-meta">
                    <div class="pending-agent-name text-break">{{ req.label || '(unnamed agent)' }}</div>
                    <div class="text-caption grey--text text--lighten-1">
                      Requested: {{ formatDuration(req.requested_ttl_seconds || ttlSeconds) }} · {{ req.requested_sliding ? 'Sliding' : 'Fixed' }}
                      · Expires {{ formatTime(req.expires_at) }}
                    </div>
                  </div>
                  <span class="user-code-badge" :aria-label="'Verification code ' + req.user_code">
                    {{ req.user_code }}
                  </span>
                </div>
                <div class="pending-request-controls">
                  <v-select
                    :value="getRequestDraft(req).ttl_seconds"
                    :items="ttlOptionsFor(getRequestDraft(req).ttl_seconds)"
                    label="TTL"
                    outlined
                    dense
                    hide-details
                    class="pending-ttl-select"
                    :disabled="busy"
                    :aria-label="'Approval TTL for ' + req.user_code"
                    @change="setRequestDraft(req, { ttl_seconds: $event })"
                  />
                  <v-switch
                    :input-value="getRequestDraft(req).sliding"
                    label="Sliding"
                    dense
                    hide-details
                    class="pending-sliding-switch ma-0 pa-0"
                    :disabled="busy"
                    :aria-label="'Approval sliding renewal for ' + req.user_code"
                    @change="setRequestDraft(req, { sliding: Boolean($event) })"
                  />
                  <div class="pending-request-actions">
                    <v-btn
                      small
                      color="success"
                      :loading="actingId === req.request_id && actingType === 'approve'"
                      :disabled="busy"
                      :aria-label="'Approve ' + req.user_code"
                      @click="ApproveRequest(req.request_id)"
                    >
                      Approve
                    </v-btn>
                    <v-btn
                      small
                      outlined
                      color="error"
                      :loading="actingId === req.request_id && actingType === 'deny'"
                      :disabled="busy"
                      :aria-label="'Deny ' + req.user_code"
                      @click="DenyRequest(req.request_id)"
                    >
                      Deny
                    </v-btn>
                  </div>
                </div>
              </div>
            </v-sheet>
          </div>
          <div v-else-if="!requestsLoading && !requestsError" class="text-body-2 grey--text py-2">
            Waiting for Agent requests... Paste the prompt above to your Agent.
          </div>
        </section>

        <section aria-label="Active keys">
          <div class="d-flex align-center flex-wrap">
            <h3 class="text-subtitle-1">Active keys</h3>
            <v-spacer />
            <v-btn text small :loading="loading" :disabled="busy" @click="LoadKeys">Refresh list</v-btn>
          </div>
          <div class="text-caption mb-2">
            Connection counts reflect the latest refresh. Adjust TTL or sliding renewal inline, or revoke a key to disconnect all of its sessions.
          </div>
          <v-alert v-if="listError" type="error" outlined dense role="alert">{{ listError }}</v-alert>
          <v-alert v-if="updateError" type="error" outlined dense role="alert">{{ updateError }}</v-alert>
          <v-alert v-if="revokeError" type="error" outlined dense role="alert">{{ revokeError }}</v-alert>
          <v-progress-linear v-if="loading" indeterminate aria-label="Loading active keys" />
          <v-simple-table v-if="keys.length" dense class="agent-keys-table">
            <thead>
              <tr>
                <th>Agent</th>
                <th>Accesses</th>
                <th>Connections</th>
                <th>Last active</th>
                <th>TTL</th>
                <th>Sliding</th>
                <th>Expires (local time)</th>
                <th>Actions</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="key in keys" :key="key.key_id">
                <td class="text-break font-weight-bold">{{ key.label || 'Unnamed' }}</td>
                <td class="text-no-wrap">{{ key.access_count || 0 }}</td>
                <td class="text-no-wrap">{{ key.active_connections }}</td>
                <td class="text-no-wrap">{{ key.last_used_at ? formatTime(key.last_used_at) : 'Never' }}</td>
                <td class="key-ttl-cell">
                  <v-select
                    :value="key.ttl_seconds"
                    :items="ttlOptionsFor(key.ttl_seconds)"
                    outlined
                    dense
                    hide-details
                    class="key-ttl-select"
                    :loading="updatingKeyId === key.key_id"
                    :disabled="busy"
                    :aria-label="'TTL for ' + (key.label || 'Unnamed key')"
                    @change="UpdateKey(key.key_id, { ttl_seconds: $event })"
                  />
                </td>
                <td class="key-sliding-cell">
                  <v-switch
                    :input-value="key.sliding"
                    dense
                    hide-details
                    class="key-sliding-switch ma-0 pa-0"
                    :disabled="busy"
                    :aria-label="'Sliding renewal for ' + (key.label || 'Unnamed key')"
                    @change="UpdateKey(key.key_id, { sliding: Boolean($event) })"
                  />
                </td>
                <td class="text-no-wrap">{{ formatTime(key.expires_at) }}</td>
                <td>
                  <v-btn
                    small
                    text
                    color="error"
                    :loading="revoking === key.key_id"
                    :disabled="busy"
                    :aria-label="'Revoke ' + (key.label || 'Unnamed key')"
                    @click="RevokeKey(key.key_id)"
                  >
                    Revoke
                  </v-btn>
                </td>
              </tr>
            </tbody>
          </v-simple-table>
          <div v-else-if="!loading && !listError" class="py-3">This room has no active keys.</div>
        </section>
      </v-card-text>
      <v-card-actions>
        <v-spacer />
        <v-btn text :disabled="busy" @click="$emit('close')">Close</v-btn>
      </v-card-actions>
    </v-card>
  </v-dialog>
</template>

<script lang="ts">
import { Vue, Component, Prop } from 'vue-property-decorator'
import {
  AgentApprovalRequest,
  AgentKey,
  UpdateAgentKeyPayload,
  agentErrorMessage,
  approveAgentRequest,
  denyAgentRequest,
  getAgentPrompt,
  listAgentKeys,
  listAgentRequests,
  revokeAgentKey,
  updateAgentKey,
} from '@/api/agent'
import { copyPrompt } from '@/utils/clipboard'

const POLL_INTERVAL_MS = 2500

export interface TTLPresetOption {
  text: string;
  value: number;
}

export interface ApprovalDraft {
  ttl_seconds: number;
  sliding: boolean;
}

@Component
export default class AgentAccess extends Vue {
  @Prop({ type: String, required: true }) readonly roomName!: string

  public ttlSeconds = 3600
  public ttlPresets: TTLPresetOption[] = [
    { text: '15m', value: 900 },
    { text: '1h', value: 3600 },
    { text: '8h', value: 28800 },
    { text: '24h', value: 86400 },
    { text: '7d', value: 604800 },
  ]
  public promptText = ''
  public requestUrl = ''
  public promptLoading = false
  public promptError = ''
  public copyStatus: 'idle' | 'copied' | 'manual' = 'idle'

  public requests: AgentApprovalRequest[] = []
  public requestDrafts: Record<string, ApprovalDraft> = {}
  public requestsLoading = false
  public requestsError = ''
  public actionError = ''
  public actingId = ''
  public actingType: '' | 'approve' | 'deny' = ''

  public keys: AgentKey[] = []
  public loading = false
  public updatingKeyId = ''
  public revoking = ''
  public listError = ''
  public updateError = ''
  public revokeError = ''

  private promptSeq = 0
  private requestsSeq = 0
  private keysSeq = 0
  private pollTimer: ReturnType<typeof setInterval> | null = null
  private destroyed = false

  get busy(): boolean {
    return this.actingId !== '' || this.updatingKeyId !== '' || this.revoking !== ''
  }

  onDialogInput(open: boolean): void {
    if (!open && !this.busy) this.$emit('close')
  }

  formatTime(value: string): string {
    const date = new Date(value)
    return Number.isNaN(date.getTime()) ? value : date.toLocaleString()
  }

  formatDuration(seconds: number): string {
    if (!Number.isFinite(seconds) || seconds <= 0) return `${this.ttlSeconds}s`
    if (seconds % 86400 === 0) return `${seconds / 86400}d`
    if (seconds % 3600 === 0) return `${seconds / 3600}h`
    if (seconds % 60 === 0) return `${seconds / 60}m`
    return `${seconds}s`
  }

  ttlOptionsFor(currentTtl: number): TTLPresetOption[] {
    if (!Number.isFinite(currentTtl) || currentTtl <= 0 || this.ttlPresets.some(p => p.value === currentTtl)) {
      return this.ttlPresets
    }
    return [...this.ttlPresets, { text: this.formatDuration(currentTtl), value: currentTtl }]
      .sort((a, b) => a.value - b.value)
  }

  getRequestDraft(req: AgentApprovalRequest): ApprovalDraft {
    const existing = this.requestDrafts[req.request_id]
    if (existing) return existing
    return {
      ttl_seconds: req.requested_ttl_seconds || this.ttlSeconds,
      sliding: Boolean(req.requested_sliding),
    }
  }

  setRequestDraft(req: AgentApprovalRequest, patch: Partial<ApprovalDraft>): void {
    const current = this.getRequestDraft(req)
    this.$set(this.requestDrafts, req.request_id, {
      ttl_seconds: patch.ttl_seconds !== undefined ? patch.ttl_seconds : current.ttl_seconds,
      sliding: patch.sliding !== undefined ? patch.sliding : current.sliding,
    })
  }

  private syncRequestDrafts(items: AgentApprovalRequest[]): void {
    const next: Record<string, ApprovalDraft> = {}
    for (const req of items) {
      const existing = this.requestDrafts[req.request_id]
      next[req.request_id] = existing || {
        ttl_seconds: req.requested_ttl_seconds || this.ttlSeconds,
        sliding: Boolean(req.requested_sliding),
      }
    }
    this.requestDrafts = next
  }

  async LoadPrompt(): Promise<void> {
    const seq = ++this.promptSeq
    this.promptLoading = true
    this.promptError = ''
    try {
      const data = await getAgentPrompt(this.roomName)
      if (!this.destroyed && seq === this.promptSeq) {
        this.promptText = data.prompt
        this.requestUrl = data.request_url
      }
    } catch (error) {
      if (!this.destroyed && seq === this.promptSeq) {
        this.promptError = 'Could not load Agent instructions: ' + agentErrorMessage(error)
      }
    } finally {
      if (!this.destroyed && seq === this.promptSeq) {
        this.promptLoading = false
      }
    }
  }

  async CopyPrompt(): Promise<void> {
    const current = this.promptText
    const textarea = this.$refs.prompt as HTMLTextAreaElement | undefined
    if (!current || !textarea) return
    this.copyStatus = 'idle'
    const copied = await copyPrompt(textarea)
    if (!this.destroyed && this.promptText === current) {
      this.copyStatus = copied ? 'copied' : 'manual'
    }
  }

  async LoadRequests(silent = false): Promise<void> {
    const seq = ++this.requestsSeq
    if (!silent) {
      this.requestsLoading = true
      this.requestsError = ''
    }
    try {
      const items = await listAgentRequests(this.roomName)
      if (!this.destroyed && seq === this.requestsSeq) {
        this.requests = items
        this.syncRequestDrafts(items)
        this.requestsError = ''
      }
    } catch (error) {
      if (!this.destroyed && seq === this.requestsSeq) {
        this.requestsError = 'Could not load approval requests: ' + agentErrorMessage(error)
      }
    } finally {
      if (!this.destroyed && seq === this.requestsSeq && !silent) {
        this.requestsLoading = false
      }
    }
  }

  async ApproveRequest(requestId: string): Promise<void> {
    if (this.busy) return
    this.actingId = requestId
    this.actingType = 'approve'
    this.actionError = ''
    const req = this.requests.find(item => item.request_id === requestId)
    const draft = this.requestDrafts[requestId]
    const ttl = draft ? draft.ttl_seconds : (req && req.requested_ttl_seconds ? req.requested_ttl_seconds : this.ttlSeconds)
    const sliding = draft ? draft.sliding : Boolean(req && req.requested_sliding)
    try {
      await approveAgentRequest(this.roomName, requestId, { ttl_seconds: ttl, sliding })
      if (!this.destroyed) {
        this.requests = this.requests.filter(item => item.request_id !== requestId)
        this.$delete(this.requestDrafts, requestId)
        this.$emit('changed')
        void this.LoadRequests(true)
        void this.LoadKeys()
      }
    } catch (error) {
      if (!this.destroyed) {
        this.actionError = 'Could not approve request: ' + agentErrorMessage(error)
      }
    } finally {
      if (!this.destroyed) {
        this.actingId = ''
        this.actingType = ''
      }
    }
  }

  async DenyRequest(requestId: string): Promise<void> {
    if (this.busy) return
    this.actingId = requestId
    this.actingType = 'deny'
    this.actionError = ''
    try {
      await denyAgentRequest(this.roomName, requestId)
      if (!this.destroyed) {
        this.requests = this.requests.filter(req => req.request_id !== requestId)
        this.$delete(this.requestDrafts, requestId)
        this.$emit('changed')
        void this.LoadRequests(true)
      }
    } catch (error) {
      if (!this.destroyed) {
        this.actionError = 'Could not deny request: ' + agentErrorMessage(error)
      }
    } finally {
      if (!this.destroyed) {
        this.actingId = ''
        this.actingType = ''
      }
    }
  }

  async LoadKeys(): Promise<void> {
    const seq = ++this.keysSeq
    this.loading = true
    this.listError = ''
    try {
      const keys = await listAgentKeys(this.roomName)
      if (!this.destroyed && seq === this.keysSeq) this.keys = keys
    } catch (error) {
      if (!this.destroyed && seq === this.keysSeq) {
        this.listError = 'Could not load keys: ' + agentErrorMessage(error)
      }
    } finally {
      if (!this.destroyed && seq === this.keysSeq) this.loading = false
    }
  }

  async UpdateKey(keyId: string, payload: UpdateAgentKeyPayload): Promise<void> {
    if (this.busy) return
    const existing = this.keys.find(key => key.key_id === keyId)
    if (existing) {
      const sameTtl = payload.ttl_seconds === undefined || payload.ttl_seconds === existing.ttl_seconds
      const sameSliding = payload.sliding === undefined || payload.sliding === existing.sliding
      if (sameTtl && sameSliding) return
    }
    this.updatingKeyId = keyId
    this.updateError = ''
    try {
      const updated = await updateAgentKey(this.roomName, keyId, payload)
      if (!this.destroyed) {
        this.keysSeq++
        this.keys = this.keys.map(key => (key.key_id === keyId ? updated : key))
        this.$emit('changed')
      }
    } catch (error) {
      if (!this.destroyed) {
        this.updateError = 'Could not update key: ' + agentErrorMessage(error)
        this.$forceUpdate()
      }
    } finally {
      if (!this.destroyed) this.updatingKeyId = ''
    }
  }

  async RevokeKey(keyId: string): Promise<void> {
    if (this.busy) return
    this.revoking = keyId
    this.revokeError = ''
    try {
      await revokeAgentKey(this.roomName, keyId)
      // DELETE completes only after the backend has closed this key's sessions.
      if (!this.destroyed) {
        this.keys = this.keys.filter(key => key.key_id !== keyId)
        this.$emit('changed')
        void this.LoadKeys()
      }
    } catch (error) {
      if (!this.destroyed) {
        this.revokeError = 'Could not revoke key: ' + agentErrorMessage(error)
      }
    } finally {
      if (!this.destroyed) this.revoking = ''
    }
  }

  mounted(): void {
    void this.LoadPrompt()
    void this.LoadRequests(false)
    void this.LoadKeys()
    this.pollTimer = setInterval(() => {
      if (!this.destroyed) void this.LoadRequests(true)
    }, POLL_INTERVAL_MS)
  }

  beforeDestroy(): void {
    this.destroyed = true
    if (this.pollTimer !== null) {
      clearInterval(this.pollTimer)
      this.pollTimer = null
    }
  }
}
</script>

<style scoped>
.copy-prompt-btn {
  max-width: 100%;
  height: auto !important;
  min-height: 36px;
  padding-top: 8px !important;
  padding-bottom: 8px !important;
  white-space: normal;
}
.copy-prompt-btn ::v-deep .v-btn__content {
  flex: 1 1 auto;
  white-space: normal;
  line-height: 1.3;
  text-align: center;
}
.agent-prompt {
  display: block;
  width: 100%;
  padding: 12px;
  border: 1px solid rgba(255, 255, 255, 0.24);
  border-radius: 4px;
  color: inherit;
  background: rgba(255, 255, 255, 0.04);
  font-family: monospace;
  font-size: 0.85rem;
  line-height: 1.45;
  resize: vertical;
}
.pending-request-card {
  border-color: rgba(255, 193, 7, 0.35) !important;
  background: rgba(255, 193, 7, 0.05) !important;
}
.pending-request-main {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.pending-request-info {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px 12px;
  min-width: 0;
  flex: 1 1 auto;
}
.pending-request-meta {
  min-width: 0;
  flex: 1 1 200px;
}
.pending-agent-name {
  font-size: 1rem;
  font-weight: 700;
  line-height: 1.3;
}
.pending-request-controls {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 12px;
}
.pending-ttl-select {
  max-width: 130px;
  min-width: 100px;
}
.pending-sliding-switch {
  flex: 0 0 auto;
}
.user-code-badge {
  display: inline-block;
  flex: 0 1 auto;
  max-width: 100%;
  height: auto;
  padding: 6px 10px;
  border-radius: 6px;
  border: 1px solid rgba(255, 193, 7, 0.55);
  background: rgba(255, 193, 7, 0.14);
  color: #ffd54f;
  font-family: monospace;
  font-size: 0.95rem;
  font-weight: 700;
  line-height: 1.35;
  letter-spacing: 0.03em;
  white-space: normal;
  overflow-wrap: anywhere;
  word-break: break-word;
}
.pending-request-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-left: auto;
  flex-shrink: 0;
}
.key-ttl-cell {
  min-width: 108px;
  padding-top: 4px !important;
  padding-bottom: 4px !important;
}
.key-ttl-select {
  max-width: 108px;
}
.key-sliding-cell {
  width: 72px;
}
.key-sliding-switch {
  display: inline-flex;
  align-items: center;
}
@media (max-width: 599px) {
  .pending-request-info {
    flex-wrap: wrap;
    gap: 8px;
  }
  .pending-request-controls {
    align-items: center;
    gap: 8px;
  }
  .pending-ttl-select {
    max-width: 120px;
  }
  .pending-request-actions {
    width: 100%;
    justify-content: flex-end;
    margin-left: 0;
    flex-wrap: wrap;
  }
  .agent-keys-table ::v-deep th,
  .agent-keys-table ::v-deep td {
    padding: 6px 8px !important;
  }
  .agent-keys-table ::v-deep td:first-child {
    min-width: 6rem;
  }
  .key-ttl-cell {
    min-width: 96px;
  }
}
</style>
