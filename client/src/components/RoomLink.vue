<template>
  <div class="room-link d-flex align-center flex-wrap">
    <v-text-field
      ref="input"
      :append-icon="showPass ? 'mdi-eye-off' : 'mdi-eye'"
      :value="showPass ? password : '••••••••'"
      @click:append="togglePass"
      @click="showPass && selectAll()"
      @focus="showPass && selectAll()"
      hide-details
      outlined
      readonly
      dense
      class="room-link-input"
      :class="{ 'room-link-input--revealed': showPass }"
    ></v-text-field>

    <div class="room-link-actions d-flex align-center flex-shrink-0">
      <v-tooltip bottom open-delay="200">
        <template v-slot:activator="{ on, attrs }">
          <v-btn
            v-bind="attrs"
            v-on="on"
            small
            depressed
            class="room-link-btn px-0"
            :color="copiedKind === 'password' ? 'success' : undefined"
            :disabled="!password"
            data-action="copy-password"
            aria-label="Copy password"
            @click="copyPassword"
          >
            <v-icon small>{{ copiedKind === 'password' ? 'mdi-check' : 'mdi-content-copy' }}</v-icon>
          </v-btn>
        </template>
        <span>{{ copiedKind === 'password' ? 'Password copied' : 'Copy password' }}</span>
      </v-tooltip>

      <v-tooltip v-if="resolvedRoom" bottom open-delay="200">
        <template v-slot:activator="{ on, attrs }">
          <v-btn
            v-bind="attrs"
            v-on="on"
            small
            depressed
            class="room-link-btn px-0"
            :color="copiedKind === 'link' ? 'success' : undefined"
            :disabled="!url"
            data-action="copy-link"
            aria-label="Copy invite link"
            @click="copyInviteLink"
          >
            <v-icon small>{{ copiedKind === 'link' ? 'mdi-check' : 'mdi-link-variant' }}</v-icon>
          </v-btn>
        </template>
        <span>{{ copiedKind === 'link' ? 'Invite link copied' : 'Copy invite link' }}</span>
      </v-tooltip>

      <v-tooltip v-if="resolvedRoom" bottom open-delay="200">
        <template v-slot:activator="{ on, attrs }">
          <v-btn
            v-bind="attrs"
            v-on="on"
            small
            depressed
            class="room-link-btn px-0"
            :disabled="!resolvedRoom.running || !url"
            :href="url"
            target="_blank"
            rel="noopener noreferrer"
            data-action="open-room"
            :aria-label="openTooltip"
          >
            <v-icon small>mdi-open-in-new</v-icon>
          </v-btn>
        </template>
        <span>{{ openTooltip }}</span>
      </v-tooltip>
    </div>
  </div>
</template>

<script lang="ts">
import { Vue, Component, Prop } from 'vue-property-decorator'
import { RoomEntry } from '@/api/index'
import { copyText } from '@/utils/clipboard'

type CopiedKind = '' | 'password' | 'link'

@Component
export default class RoomLink extends Vue {
  @Prop(String) readonly roomId?: string
  @Prop(Object) readonly room?: RoomEntry
  @Prop(String) readonly password!: string
  @Prop({ type: String, default: '' }) readonly username!: string
  @Prop({ type: String, default: '' }) readonly label!: string

  public showPass = false
  public copiedKind: CopiedKind = ''

  private copiedTimeout = 0

  get resolvedRoom(): RoomEntry | undefined {
    if (this.room) return this.room
    if (!this.roomId) return undefined
    return this.$store?.state?.rooms?.find(({ id }: RoomEntry) => id == this.roomId)
  }

  get url(): string {
    if (!this.resolvedRoom || !this.resolvedRoom.url) return ''
    const query = this.username
      ? 'usr=' + encodeURIComponent(this.username) + '&pwd=' + encodeURIComponent(this.password)
      : 'pwd=' + encodeURIComponent(this.password)
    return this.resolvedRoom.url + '?' + query
  }

  get openTooltip(): string {
    return this.label || 'Open room'
  }

  togglePass(): void {
    this.showPass = !this.showPass
    if (this.showPass) {
      window.setTimeout(() => {
        this.selectAll()
      }, 0)
    }
  }

  selectAll(): void {
    const inputComp = this.$refs.input as (Vue & { $el?: HTMLElement }) | undefined
    inputComp?.$el?.querySelector('input')?.select()
  }

  private markCopied(kind: CopiedKind): void {
    if (this.copiedTimeout) {
      window.clearTimeout(this.copiedTimeout)
    }
    this.copiedKind = kind
    this.copiedTimeout = window.setTimeout(() => {
      this.copiedKind = ''
      this.copiedTimeout = 0
    }, 2000)
  }

  async copyPassword(): Promise<boolean> {
    if (!this.password) return false
    const container = this.$el instanceof HTMLElement ? this.$el : null
    const ok = await copyText(this.password, container)
    if (ok) {
      this.markCopied('password')
    }
    return ok
  }

  async copyInviteLink(): Promise<boolean> {
    if (!this.url) return false
    const container = this.$el instanceof HTMLElement ? this.$el : null
    const ok = await copyText(this.url, container)
    if (ok) {
      this.markCopied('link')
    }
    return ok
  }

  beforeDestroy(): void {
    if (this.copiedTimeout) {
      window.clearTimeout(this.copiedTimeout)
      this.copiedTimeout = 0
    }
  }
}
</script>

<style scoped>
.room-link {
  gap: 8px;
  min-width: 0;
}
.room-link-input {
  flex: 1 1 130px;
  min-width: 0;
}
.room-link-input--revealed ::v-deep input {
  font-family: monospace;
  font-size: 0.85rem;
}
.room-link-actions {
  gap: 6px;
}
.room-link-btn {
  min-width: 34px !important;
  width: 34px;
}
</style>
