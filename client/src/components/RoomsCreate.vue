<template>
  <v-card>
    <v-card-title class="d-flex align-center justify-space-between py-3 px-4">
      <span class="text-h6">Create new Room</span>
      <v-btn icon small aria-label="Close create room dialog" @click="Close">
        <v-icon small>mdi-close</v-icon>
      </v-btn>
    </v-card-title>
    <v-divider />
    <v-card-text class="pt-4 pb-2">
      <v-form
        ref="form"
        v-model="valid"
        lazy-validation
      >
        <v-row align="center">
          <v-col cols="12" :sm="showTopImageSelect ? 6 : 12" class="py-1">
            <v-text-field
              label="Room name"
              v-model="data.name"
              :rules="roomNameRules"
              autocomplete="off"
              :hint="!data.name ? 'Leave blank for a random name' : ''"
              persistent-hint
              dense
              outlined
            ></v-text-field>
          </v-col>
          <v-col v-if="showTopImageSelect" cols="12" sm="6" class="py-1">
            <v-select
              label="Neko image"
              :items="nekoImages"
              v-model="data.neko_image"
              class="image-select"
              dense
              outlined
              hide-details="auto"
              :menu-props="{ maxWidth: 'min(552px, calc(100vw - 96px))', maxHeight: 360 }"
            >
              <template v-slot:selection="{ item }">
                <span class="profile-selection" :title="item">{{ formatImage(item).short }}</span>
              </template>
              <template v-slot:item="{ item, attrs, on }">
                <v-list-item v-bind="attrs" v-on="on" class="profile-option" :title="item">
                  <v-list-item-content>
                    <div class="profile-option-name">{{ formatImage(item).short }}</div>
                    <div v-if="formatImage(item).short !== item" class="profile-option-detail">{{ item }}</div>
                  </v-list-item-content>
                </v-list-item>
              </template>
            </v-select>
          </v-col>
        </v-row>

        <template v-if="storageEnabled">
          <v-select
            v-model="data.profile_id"
            :items="profileOptions"
            label="Browser profile"
            class="browser-profile-select"
            dense
            outlined
            :menu-props="{ maxWidth: 'min(552px, calc(100vw - 96px))', maxHeight: 360, contentClass: 'browser-profile-menu' }"
            :hint="profileHint"
            persistent-hint
            :disabled="profilesLoading"
            @change="onProfileChange"
          >
            <template v-slot:selection="{ item }">
              <span class="profile-selection" :title="item.text">{{ item.profileName || item.text }}</span>
            </template>
            <template v-slot:item="{ item, attrs, on }">
              <v-list-item v-bind="attrs" v-on="on" class="profile-option">
                <v-list-item-content>
                  <div class="profile-option-name" :title="item.text">{{ item.profileName || item.text }}</div>
                  <div class="profile-option-detail">{{ item.binding || 'A new independent profile will be created.' }}</div>
                </v-list-item-content>
              </v-list-item>
            </template>
          </v-select>
          <v-checkbox
            v-if="data.profile_id && !selectedProfileBound"
            v-model="data.clone_profile"
            label="Fork an independent copy instead of reusing directly"
            hide-details
            dense
            class="mt-2"
          />
          <v-text-field
            v-if="!data.profile_id || willForkProfile"
            v-model="data.profile_name"
            :label="willForkProfile ? 'Forked profile name (optional)' : 'New profile name (optional)'"
            maxlength="120"
            dense
            outlined
            class="mt-3"
            :hint="willForkProfile ? 'Defaults to the room name. Copies cookies, extensions, storage, and Downloads.' : 'Defaults to the room name.'"
            persistent-hint
          />
          <v-alert v-if="profilesError" type="error" dense outlined class="mt-2">{{ profilesError }}</v-alert>
        </template>

        <v-row v-if="!usesMux" align="center" class="mt-1">
          <v-col cols="12" sm="6" class="py-1">
            <v-text-field
              label="Max connections"
              type="number"
              dense
              outlined
              :rules="[ rules.required, rules.nonZero, rules.onlyPositive ]"
              v-model="data.max_connections"
            ></v-text-field>
          </v-col>
        </v-row>

        <!-- Secondary & Advanced Settings (collapsed by default) -->
        <v-expansion-panels v-model="openPanels" multiple flat class="create-advanced-panels mt-4">
          <!-- Passwords & Access -->
          <v-expansion-panel class="create-advanced-panel">
            <v-expansion-panel-header class="create-panel-header px-3 py-2">
              <span class="create-panel-title">Passwords &amp; Access</span>
              <span class="create-panel-summary text-caption grey--text ml-2">Auto-generated if blank</span>
            </v-expansion-panel-header>
            <v-expansion-panel-content class="create-panel-body">
              <v-row align="center" class="mt-1">
                <v-col cols="12" sm="6" class="py-1">
                  <v-text-field
                    label="User password"
                    v-model="data.user_pass"
                    :append-icon="showUserPass ? 'mdi-eye-off' : 'mdi-eye'"
                    :type="showUserPass ? 'text' : 'password'"
                    @click:append="showUserPass = !showUserPass"
                    autocomplete="off"
                    hint="Leave blank to auto-generate"
                    persistent-hint
                    dense
                    outlined
                  ></v-text-field>
                </v-col>
                <v-col cols="12" sm="6" class="py-1">
                  <v-text-field
                    label="Admin password"
                    v-model="data.admin_pass"
                    :append-icon="showAdminPass ? 'mdi-eye-off' : 'mdi-eye'"
                    :type="showAdminPass ? 'text' : 'password'"
                    @click:append="showAdminPass = !showAdminPass"
                    autocomplete="off"
                    hint="Leave blank to auto-generate"
                    persistent-hint
                    dense
                    outlined
                  ></v-text-field>
                </v-col>
              </v-row>
              <v-row align="start" class="mt-1">
                <v-col cols="12" sm="6" class="py-1">
                  <v-checkbox
                    v-model="data.control_protection"
                    label="Enable control protection"
                    hide-details
                    dense
                    class="mt-0"
                  ></v-checkbox>
                  <div class="create-checkbox-hint text-caption grey--text">Admin must be in the room for users to take control.</div>
                </v-col>
                <v-col cols="12" sm="6" class="py-1">
                  <v-checkbox
                    v-model="data.implicit_control"
                    label="Enable implicit control"
                    hide-details
                    dense
                    class="mt-0"
                  ></v-checkbox>
                  <div class="create-checkbox-hint text-caption grey--text">Users can take control without requesting first.</div>
                </v-col>
              </v-row>
            </v-expansion-panel-content>
          </v-expansion-panel>

          <!-- Display & Media -->
          <v-expansion-panel class="create-advanced-panel">
            <v-expansion-panel-header class="create-panel-header px-3 py-2">
              <span class="create-panel-title">Display &amp; Media</span>
              <span class="create-panel-summary text-caption grey--text ml-2">{{ data.screen }} · {{ data.video_codec }}</span>
            </v-expansion-panel-header>
            <v-expansion-panel-content class="create-panel-body">
              <v-row align="center" class="mt-1">
                <v-col cols="12" sm="6" class="py-1">
                  <v-select
                    label="Initial screen configuration"
                    :items="availableScreens"
                    v-model="data.screen"
                    dense
                    outlined
                    hide-details="auto"
                  ></v-select>
                </v-col>
                <v-col cols="12" sm="6" class="py-1">
                  <div class="d-flex align-center">
                    <v-text-field
                      :disabled="!maxFpsEnabled"
                      :rules="maxFpsEnabled ? [ rules.required, rules.nonZero, rules.onlyPositive ] : []"
                      label="Max FPS"
                      v-model="data.video_max_fps"
                      dense
                      outlined
                      hide-details="auto"
                    ></v-text-field>
                    <v-checkbox
                      v-model="maxFpsEnabled"
                      hide-details
                      dense
                      class="shrink ml-2 mt-0"
                      aria-label="Enable max FPS limit"
                    ></v-checkbox>
                  </div>
                </v-col>
              </v-row>
              <v-row align="center" class="mt-1">
                <v-col cols="12" sm="6" class="py-1">
                  <v-select
                    label="Video codec"
                    :items="videoCodecs"
                    v-model="data.video_codec"
                    dense
                    outlined
                    hide-details="auto"
                  ></v-select>
                </v-col>
                <v-col cols="12" sm="6" class="py-1">
                  <v-text-field
                    label="Video bitrate"
                    type="number"
                    :rules="[ rules.required, rules.nonZero, rules.onlyPositive ]"
                    v-model="data.video_bitrate"
                    dense
                    outlined
                    hide-details="auto"
                  ></v-text-field>
                </v-col>
              </v-row>
              <v-row align="center" class="mt-1">
                <v-col cols="12" sm="6" class="py-1">
                  <v-select
                    label="Audio codec"
                    :items="audioCodecs"
                    v-model="data.audio_codec"
                    dense
                    outlined
                    hide-details="auto"
                  ></v-select>
                </v-col>
                <v-col cols="12" sm="6" class="py-1">
                  <v-text-field
                    label="Audio bitrate"
                    type="number"
                    :rules="[ rules.required, rules.nonZero, rules.onlyPositive ]"
                    v-model="data.audio_bitrate"
                    dense
                    outlined
                    hide-details="auto"
                  ></v-text-field>
                </v-col>
              </v-row>
            </v-expansion-panel-content>
          </v-expansion-panel>

          <!-- Browser Policy -->
          <v-expansion-panel class="create-advanced-panel">
            <v-expansion-panel-header class="create-panel-header px-3 py-2">
              <span class="create-panel-title">Browser policy</span>
              <span class="create-panel-summary text-caption grey--text ml-2">
                {{ browserPolicyEnabled ? 'Enabled' : 'Disabled' }}
              </span>
            </v-expansion-panel-header>
            <v-expansion-panel-content class="create-panel-body">
              <v-checkbox
                v-model="browserPolicyEnabled"
                :disabled="!browserPolicyConfig || !storageEnabled"
                label="Apply managed browser policy"
                hide-details
                dense
                class="mt-1 mb-2"
              ></v-checkbox>

              <v-alert
                v-if="!storageEnabled"
                border="left"
                type="warning"
                dense
                outlined
                class="mb-0"
              >
                Browser policy is unavailable because storage is not enabled.
              </v-alert>
              <template v-else-if="browserPolicyConfig">
                <v-select
                  v-model="browserPolicyContent.extensions"
                  label="Extensions"
                  :items="browserPolicyExtensions"
                  multiple
                  dense
                  outlined
                  hide-details="auto"
                  class="mt-2"
                  :disabled="!browserPolicyEnabled"
                ></v-select>

                <v-checkbox
                  v-model="browserPolicyContent.developer_tools"
                  label="Enable developer tools"
                  hide-details
                  dense
                  class="mt-2"
                  :disabled="!browserPolicyEnabled"
                ></v-checkbox>
                <div class="text-caption grey--text mt-2">
                  Browser data is retained in the selected durable profile.
                </div>
              </template>
              <v-alert
                v-else
                border="left"
                type="info"
                dense
                outlined
                class="mb-0"
              >
                Browser policy is not available for this image.
              </v-alert>
            </v-expansion-panel-content>
          </v-expansion-panel>

          <!-- Expert Settings -->
          <v-expansion-panel class="create-advanced-panel">
            <v-expansion-panel-header class="create-panel-header px-3 py-2">
              <span class="create-panel-title">Expert settings</span>
              <span class="create-panel-summary text-caption grey--text ml-2">Pipelines, envs, mounts, resources, network</span>
            </v-expansion-panel-header>
            <v-expansion-panel-content class="create-panel-body">
              <v-select
                v-if="!showTopImageSelect"
                label="Neko image"
                :items="nekoImages"
                v-model="data.neko_image"
                class="image-select mt-1 mb-2"
                dense
                outlined
                hide-details="auto"
                :menu-props="{ maxWidth: 'min(552px, calc(100vw - 96px))', maxHeight: 360 }"
              >
                <template v-slot:selection="{ item }">
                  <span class="profile-selection" :title="item">{{ formatImage(item).short }}</span>
                </template>
                <template v-slot:item="{ item, attrs, on }">
                  <v-list-item v-bind="attrs" v-on="on" class="profile-option" :title="item">
                    <v-list-item-content>
                      <div class="profile-option-name">{{ formatImage(item).short }}</div>
                      <div v-if="formatImage(item).short !== item" class="profile-option-detail">{{ item }}</div>
                    </v-list-item-content>
                  </v-list-item>
                </template>
              </v-select>

              <v-row align="center" no-gutters>
                <v-checkbox
                  v-model="videoPipelineEnabled"
                  hide-details
                  dense
                  class="shrink mr-2 mt-0"
                ></v-checkbox>
                <v-textarea
                  :disabled="!videoPipelineEnabled"
                  label="Video pipeline"
                  :rows="1"
                  auto-grow
                  v-model="data.video_pipeline"
                ></v-textarea>
              </v-row>
              <v-row align="center" no-gutters>
                <v-checkbox
                  v-model="audioPipelineEnabled"
                  hide-details
                  dense
                  class="shrink mr-2 mt-0"
                ></v-checkbox>
                <v-textarea
                  :disabled="!audioPipelineEnabled"
                  label="Audio pipeline"
                  :rows="1"
                  auto-grow
                  v-model="data.audio_pipeline"
                ></v-textarea>
              </v-row>
              <v-row align="center" no-gutters>
                <v-checkbox
                  v-model="broadcastPipelineEnabled"
                  hide-details
                  dense
                  class="shrink mr-2 mt-0"
                ></v-checkbox>
                <v-textarea
                  :disabled="!broadcastPipelineEnabled"
                  label="Broadcast pipeline"
                  :rows="1"
                  auto-grow
                  v-model="data.broadcast_pipeline"
                ></v-textarea>
              </v-row>

              <v-row align="center" no-gutters class="mt-2">
                <div class="text-subtitle-2">Environment variables</div>
                <v-btn @click="addEnv" icon small color="green" aria-label="Add environment variable"><v-icon small>mdi-plus</v-icon></v-btn>
              </v-row>
              <v-row align="center" v-for="({ key, val }, index) in envList" :key="'env-'+index">
                <v-col cols="12" sm class="py-0">
                  <v-text-field
                    label="Key"
                    :value="key"
                    @input="setEnv(index, { key: $event, val })"
                    autocomplete="off"
                    dense
                  ></v-text-field>
                </v-col>
                <div class="d-none d-sm-block"> = </div>
                <v-col cols="10" sm class="py-0">
                  <v-text-field
                    label="Value"
                    :value="val"
                    @input="setEnv(index, { key, val: $event })"
                    autocomplete="off"
                    dense
                  ></v-text-field>
                </v-col>
                <v-col cols="2" sm="auto" class="py-0 text-right">
                  <v-btn @click="delEnv(index)" icon small color="red"><v-icon small>mdi-close</v-icon></v-btn>
                </v-col>
              </v-row>

              <v-row align="center" no-gutters class="mt-3">
                <div class="text-subtitle-2">Mounts</div>
                <v-btn @click="addMount" icon small color="green" aria-label="Add mount"><v-icon small>mdi-plus</v-icon></v-btn>
              </v-row>
              <v-row align="center" class="mb-1" v-for="({ type, host_path, container_path }, index) in data.mounts" :key="'mount-'+index">
                <v-col class="py-0" cols="12" sm="3">
                  <v-select
                    label="Type"
                    :items="mountTypes"
                    :value="type"
                    dense
                    @input="setMount(index, { type: $event, host_path, container_path })"
                  ></v-select>
                </v-col>
                <v-col cols="12" sm class="py-0 pl-sm-0">
                  <v-text-field
                    label="Host path"
                    :value="host_path"
                    @input="setMount(index, { type, host_path: $event, container_path })"
                    :rules="[ rules.absolutePath ]"
                    autocomplete="off"
                    dense
                  ></v-text-field>
                </v-col>
                <div class="d-none d-sm-block"> : </div>
                <v-col cols="10" sm class="py-0">
                  <v-text-field
                    label="Container path"
                    :value="container_path"
                    @input="setMount(index, { type, host_path, container_path: $event})"
                    :rules="[ rules.absolutePath ]"
                    autocomplete="off"
                    dense
                  ></v-text-field>
                </v-col>
                <v-col cols="2" sm="auto" class="py-0 text-right">
                  <v-btn @click="delMount(index)" icon small color="red"><v-icon small>mdi-close</v-icon></v-btn>
                </v-col>
              </v-row>
              <v-row align="center" no-gutters v-if="data.mounts && data.mounts.length > 0">
                <v-alert
                  border="left"
                  type="warning"
                  dense
                  outlined
                  v-if="!storageEnabled"
                  style="width: 100%"
                >
                  Private and Template mounts are unavailable because storage is not enabled.
                </v-alert>
                <p class="text-caption grey--text mb-2">
                  <span :style="{ opacity: !storageEnabled ? 0.35 : 1 }">
                    <strong>Private</strong>: relative to <code>&lt;profile storage&gt;/</code>.
                    <strong>Template</strong>: relative to <code>&lt;storage&gt;/templates/</code> (ro).
                  </span>
                  <strong>Protected</strong>: whitelisted host path (ro).
                  <strong>Public</strong>: whitelisted host path.
                </p>
              </v-row>

              <div class="text-subtitle-2 mt-2">Resources</div>
              <v-row align="center" v-if="data.resources">
                <v-col cols="12" sm="6" class="pt-6 pt-sm-4">
                  <v-slider
                    v-model="data.resources.memory"
                    label="Memory"
                    thumb-label="always"
                    :thumb-size="30"
                    :min="0"
                    :max="8*1e9"
                    :step="0.2*1e9"
                    color="blue"
                    hide-details
                  >
                    <template v-slot:thumb-label="{ value }">
                      <span v-if="value">{{ value | memory }}</span>
                      <span v-else>N/A</span>
                    </template>
                  </v-slider>
                </v-col>
                <v-col cols="12" sm="6" class="pt-6 pt-sm-4">
                  <v-slider
                    v-model="data.resources.nano_cpus"
                    label="CPUs"
                    thumb-label="always"
                    :thumb-size="30"
                    :min="0"
                    :max="8*1e9"
                    :step="0.2*1e9"
                    color="blue"
                    hide-details
                  >
                    <template v-slot:thumb-label="{ value }">
                      <span v-if="value">{{ value | nanocpus }}</span>
                      <span v-else>N/A</span>
                    </template>
                  </v-slider>
                </v-col>
              </v-row>
              <v-row align="center" v-if="data.resources">
                <v-col cols="12" sm="6" class="pt-6 pt-sm-4">
                  <v-slider
                    v-model="data.resources.shm_size"
                    label="Shared memory"
                    thumb-label="always"
                    :thumb-size="30"
                    :min="0"
                    :max="20*1e9"
                    :step="0.2*1e9"
                    color="blue"
                    hide-details
                  >
                    <template v-slot:thumb-label="{ value }">
                      <span v-if="value">{{ value | memory }}</span>
                      <span v-else>N/A</span>
                    </template>
                  </v-slider>
                </v-col>
                <v-col cols="12" sm="6">
                  <v-checkbox
                    @change="$set(data.resources, 'gpus', $event ? ['all'] : [])"
                    label="Enable Nvidia GPU support"
                    hide-details
                    dense
                    class="mt-0"
                  ></v-checkbox>
                  <div class="create-checkbox-hint text-caption grey--text">Requires Nvidia docker runtime.</div>
                </v-col>
              </v-row>
              <v-row align="center" v-if="data.resources">
                <v-col class="pt-0">
                  <v-combobox
                    class="pt-0"
                    label="Devices"
                    v-model="data.resources.devices"
                    :items="[ '/dev/dri/renderD128' ]"
                    multiple
                    dense
                  >
                    <template v-slot:selection="{ attrs, item, parent, selected }">
                      <v-chip
                        v-bind="attrs"
                        :input-value="selected"
                        label
                        small
                      >
                        <span class="pr-2">{{ item }}</span>
                        <v-icon small @click="parent.selectItem(item)">$delete</v-icon>
                      </v-chip>
                    </template>
                  </v-combobox>
                </v-col>
              </v-row>

              <div class="text-subtitle-2 mt-2">Network</div>
              <v-row align="start" class="mt-0 mb-1">
                <v-col cols="12" sm="6" class="py-0">
                  <v-text-field
                    label="Hostname"
                    v-model="data.hostname"
                    autocomplete="off"
                    hint="Leave empty to use container name."
                    persistent-hint
                    dense
                  ></v-text-field>
                </v-col>
                <v-col cols="12" sm="6" class="py-0">
                  <v-combobox
                    class="pt-0"
                    label="DNS"
                    v-model="data.dns"
                    multiple
                    hint="Leave empty to use system defaults."
                    persistent-hint
                    dense
                  >
                    <template v-slot:selection="{ attrs, item, parent, selected }">
                      <v-chip
                        v-bind="attrs"
                        :input-value="selected"
                        label
                        small
                      >
                        <span class="pr-2">{{ item }}</span>
                        <v-icon small @click="parent.selectItem(item)">$delete</v-icon>
                      </v-chip>
                    </template>
                  </v-combobox>
                </v-col>
              </v-row>
            </v-expansion-panel-content>
          </v-expansion-panel>
        </v-expansion-panels>
      </v-form>
    </v-card-text>
    <v-card-actions class="create-actions flex-wrap justify-end">
      <v-btn
        color="gray darken-1"
        text
        @click="Close"
      >
        Close
      </v-btn>
      <v-btn
        color="blue"
        dark
        @click="Create(false)"
        :loading="loading && !loadingWithStart"
      >
        Create
      </v-btn>
      <v-btn
        color="green"
        dark
        @click="CreateAndStart()"
        :loading="loadingWithStart"
      >
        Create and start
      </v-btn>
    </v-card-actions>
  </v-card>
</template>

<script lang="ts">
import { Vue, Component, Ref } from 'vue-property-decorator'
import { AxiosError } from 'axios'
import { randomPassword } from '@/utils/random'
import { roomNameRules } from '@/utils/room-name'
import { formatNekoImage } from '@/utils/neko-image'

import {
  RoomSettings,
  BrowserProfile,
  BrowserPolicyContent,
  BrowserPolicyExtension,
  BrowserPolicyTypeEnum,
  RoomMount,
  RoomMountTypeEnum,
} from '@/api/index'

export type VForm = Vue & {
  validate: () => boolean;
  resetValidation: () => boolean;
  reset: () => void;
}

@Component
export default class RoomsCreate extends Vue {
  @Ref('form') readonly _form!: VForm

  public profilesLoading = false
  public profilesError = ''
  public valid = true
  public roomNameRules = roomNameRules

  public openPanels: number[] = []

  public showUserPass = false
  public showAdminPass = false

  public maxFpsEnabled = true
  public videoPipelineEnabled = false
  public audioPipelineEnabled = false
  public broadcastPipelineEnabled = false
  public browserPolicyEnabled = false

  public loading = false
  public loadingWithStart = false
  public data: RoomSettings = JSON.parse(JSON.stringify(this.$store.state.defaultRoomSettings))
  public browserPolicyContent: BrowserPolicyContent = JSON.parse(JSON.stringify(this.$store.state.defaultBrowserPolicyContent))
  public envList: { key: string; val: string }[] = []

  // eslint-disable-next-line
  public rules: any = {
    // eslint-disable-next-line
    required(val: any) {
      return val === null || typeof val === 'undefined' || val === '' ? 'This field is mandatory.' : true
    },
    onlyPositive(val: number) {
      return val < 0 ? 'Value cannot be negative.' : true
    },
    nonZero(val: string) {
      return val === '0' ? 'Value cannot be zero.' : true
    },
    absolutePath(val: string) {
      return val[0] !== '/' ? 'Must be absolute path, starting with /.' : true
    }
  }

  get nekoImages() {
    return this.$store.state.roomsConfig.neko_images || []
  }

  get showTopImageSelect(): boolean {
    return this.nekoImages.length > 1
  }

  formatImage(image?: string) {
    return formatNekoImage(image)
  }

  get storageEnabled() {
    return this.$store.state.roomsConfig.storage_enabled
  }

  get usesMux() {
    return this.$store.state.roomsConfig.uses_mux
  }

  get videoCodecs() {
    return this.$store.state.videoCodecs
  }

  get audioCodecs() {
    return this.$store.state.audioCodecs
  }

  get availableScreens() {
    return this.$store.state.availableScreens
  }

  get mountTypes() {
    return [
      ...(this.storageEnabled ? [
        {
          text: 'Private',
          value: 'private',
        },
        {
          text: 'Template',
          value: 'template',
        },
      ] : []),
      {
        text: 'Protected',
        value: 'protected',
      },
      {
        text: 'Public',
        value: 'public',
      },
    ]
  }

  get browserPolicyConfig() {
    const nekoImage = this.data.neko_image
    if (!nekoImage) return undefined

    return this.$store.state.browserPolicyConfig.find(
      ({ images }: { images: string[] }): boolean => images.some(
        (image: string): boolean => nekoImage.includes(image)
      )
    )
  }

  get browserPolicyExtensions() {
    const config = this.browserPolicyConfig
    if (!config) return []

    return this.$store.state.browserPolicyExtensions.map(({ text, value: values }: {
      text: string;
      value: Record<BrowserPolicyTypeEnum, BrowserPolicyExtension>;
    }) => {
      const value = values[config.type as BrowserPolicyTypeEnum]
      if (!value) return undefined
      return { text, value }
    })
  }

  get selectedProfile(): BrowserProfile | undefined {
    if (!this.data.profile_id) return undefined
    return this.$store.state.profiles.find((p: BrowserProfile) => p.id === this.data.profile_id)
  }

  get selectedProfileBound(): boolean {
    return Boolean(this.selectedProfile && this.selectedProfile.room_id)
  }

  get willForkProfile(): boolean {
    return Boolean(this.data.profile_id && (this.selectedProfileBound || this.data.clone_profile))
  }

  get profileHint(): string {
    if (this.selectedProfileBound && this.selectedProfile) {
      return `In use by ${this.selectedProfile.room_name} — will fork an independent copy.`
    }
    if (this.data.profile_id && this.data.clone_profile) {
      return 'Will fork an independent copy and leave the original untouched.'
    }
    if (this.data.profile_id) {
      return 'Available — will bind and reuse this profile directly.'
    }
    return 'Reuse an existing profile, fork a bound one, or create a new durable profile.'
  }

  onProfileChange(value: string) {
    if (!value) {
      this.data.clone_profile = false
      return
    }
    const chosen = this.$store.state.profiles.find((p: BrowserProfile) => p.id === value)
    this.data.clone_profile = Boolean(chosen && chosen.room_id)
  }

  get profileOptions() {
    return [
      { text: 'Create a new durable profile', value: '' },
      ...this.$store.state.profiles.map((profile: BrowserProfile) => ({
        text: `${profile.name} (${profile.id})${profile.room_id ? ' — bound to ' + profile.room_name : ''}`,
        profileName: profile.name,
        binding: profile.room_id
          ? `In use by ${profile.room_name} — will fork an independent copy`
          : 'Available — will reuse directly',
        value: profile.id,
      })),
    ]
  }

  addEnv() {
    Vue.set(this, 'envList', [ ...this.envList, { key: '', val: '' } ])
  }

  setEnv(index: number, data: { key: string; val: string }) {
    Vue.set(this.envList, index, data)
  }

  delEnv(index: number) {
    Vue.delete(this.envList, index)
  }

  addMount() {
    const type = this.storageEnabled ? RoomMountTypeEnum.private : RoomMountTypeEnum.public
    Vue.set(this.data, 'mounts', [ ...(this.data.mounts || []), { type, host_path: '', container_path: '' } ])
  }

  setMount(index: number, data: RoomMount) {
    let mounts = this.data.mounts || []
    if (index >= mounts.length) {
      mounts = [ ...mounts, data ]
    } else {
      mounts[index] = data
    }
    Vue.set(this.data, 'mounts', [ ...mounts ])
  }

  delMount(index: number) {
    const mounts = this.data.mounts || []
    mounts.splice(index, 1)
    Vue.set(this.data, 'mounts', [ ...mounts ])
  }

  async CreateAndStart() {
    this.loadingWithStart = true
    try {
      await this.Create(true)
    } finally {
      this.loadingWithStart = false
    }
  }

  async Create(start = false) {
    const valid = this._form.validate()
    if (!valid) return

    this.loading = true

    try {
      const envs = this.envList.reduce((obj, { key, val }) => ({ ...obj, [key]: val }), {})

      await this.$store.dispatch(start ? 'ROOMS_CREATE_AND_START' : 'ROOMS_CREATE', {
        ...this.data,
        // eslint-disable-next-line
        clone_profile: this.willForkProfile,
        // eslint-disable-next-line
        profile_name: (!this.data.profile_id || this.willForkProfile) ? this.data.profile_name : '',
        // eslint-disable-next-line
        user_pass: this.data.user_pass || randomPassword(),
        // eslint-disable-next-line
        admin_pass: this.data.admin_pass || randomPassword(),
        // eslint-disable-next-line
        max_connections: Number(this.data.max_connections), // ignored when uses mux
        // eslint-disable-next-line
        control_protection: Boolean(this.data.control_protection),
        // eslint-disable-next-line
        video_bitrate: Number(this.data.video_bitrate),
        // eslint-disable-next-line
        video_pipeline: this.videoPipelineEnabled ? this.data.video_pipeline : '',
        // eslint-disable-next-line
        video_max_fps: this.maxFpsEnabled ? Number(this.data.video_max_fps) : 0,
        // eslint-disable-next-line
        audio_bitrate: Number(this.data.audio_bitrate),
        // eslint-disable-next-line
        audio_pipeline: this.audioPipelineEnabled ? this.data.audio_pipeline : '',
        // eslint-disable-next-line
        broadcast_pipeline: this.broadcastPipelineEnabled ? this.data.broadcast_pipeline : '',
        envs,
        // eslint-disable-next-line
        browser_policy: this.browserPolicyEnabled && this.browserPolicyConfig ? {
          type: this.browserPolicyConfig.type,
          path: this.browserPolicyConfig.path,
          content: this.browserPolicyContent
        } : undefined,
      })
      this.Clear()
      this.$emit('finished', true)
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
      this.loading = false
    }
  }

  Clear() {
    this._form.resetValidation()
    this.openPanels = []
    this.data = {
      ...JSON.parse(JSON.stringify(this.$store.state.defaultRoomSettings)),
      // eslint-disable-next-line
      neko_image: this.nekoImages[0],
    }
    this.browserPolicyContent = JSON.parse(JSON.stringify(this.$store.state.defaultBrowserPolicyContent))
    this.envList = Object.entries({ ...this.data.envs }).map(([ key, val ]) => ({ key, val }))
  }

  Close() {
    this.Clear()
    this.$emit('finished', true)
  }

  async mounted() {
    this.Clear()
    if (!this.storageEnabled) return
    this.profilesLoading = true
    try { await this.$store.dispatch('PROFILES_LOAD') }
    catch { this.profilesError = 'Could not load profiles. Close and reopen this dialog to retry.' }
    finally { this.profilesLoading = false }
  }
}
</script>

<style scoped>
.create-actions { gap: 8px; }
.create-actions ::v-deep .v-btn + .v-btn { margin-left: 0; }
.browser-profile-select { margin-top: 14px; }
.image-select ::v-deep .v-select__selections,
.browser-profile-select ::v-deep .v-select__selections { flex-wrap: nowrap; }
.profile-selection { min-width: 0; max-width: 100%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.profile-option { min-width: 0; }
.profile-option-name { white-space: nowrap; line-height: 1.4; overflow: hidden; text-overflow: ellipsis; font-weight: 500; }
.profile-option-detail { white-space: nowrap; overflow: hidden; text-overflow: ellipsis; font-size: 12px; line-height: 1.4; opacity: .75; margin-top: 3px; }
.create-advanced-panels {
  border-radius: 8px;
  border: 1px solid rgba(255, 255, 255, 0.1);
  overflow: hidden;
}
.create-advanced-panel {
  background: rgba(255, 255, 255, 0.025) !important;
}
.create-panel-header {
  min-height: 42px !important;
}
.create-panel-title {
  font-size: 0.85rem;
  font-weight: 500;
  flex: 0 0 auto;
}
.create-panel-summary {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  min-width: 0;
}
.create-panel-body ::v-deep .v-expansion-panel-content__wrap {
  padding: 4px 12px 12px;
}
.create-checkbox-hint {
  margin-left: 32px;
  line-height: 1.35;
}
</style>
