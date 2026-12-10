<template>
  <v-container class="home-container py-4 py-sm-6">

    <div v-if="configConnections" class="ports-gauge text-center mb-4">
      <div class="ports-gauge-label mb-2">Ports used:</div>
      <v-progress-circular
        :rotate="270"
        :size="gaugeSize"
        :width="gaugeWidth"
        :value="(usedConnections / configConnections) * 100"
        :color="usedConnections == configConnections ? 'red' : 'blue'"
      >
        {{ usedConnections }} / {{ configConnections }}
      </v-progress-circular>
    </div>

    <v-row align="center" class="mb-2">
      <v-col cols="12" sm="auto" class="d-flex align-center py-2">
        <v-select
          v-model="autoRefresh"
          :items="autoRefreshItems"
          dense
          outlined
          hide-details
          label="Auto refresh"
          class="auto-refresh-select mr-2"
        ></v-select>
        <v-tooltip right open-delay="300">
          <template v-slot:activator="{ on, attrs }">
            <v-btn v-bind="attrs" v-on="on" @click="LoadRooms" color="green" icon><v-icon>mdi-reload</v-icon></v-btn>
          </template>
          <span>Manual refresh</span>
        </v-tooltip>
      </v-col>
      <v-col cols="12" sm class="home-actions d-flex flex-wrap align-center justify-sm-end py-2">
        <Profiles />
        <RoomsQuick />
        <span>
          <v-dialog v-model="dialog" persistent max-width="600px">
            <template v-slot:activator="{ on, attrs }">
              <v-btn
                v-bind="attrs"
                v-on="on"
                color="success"
                dark
              >
                + Add room
              </v-btn>
            </template>

            <RoomsCreate v-if="dialog" @finished="dialog = false" />
          </v-dialog>
        </span>
      </v-col>
    </v-row>

    <RoomsList :loading="loading" :show-image-column="showImageColumn" />

    <div class="image-tools mt-4">
      <v-btn
        text
        x-small
        color="grey"
        class="image-tools-toggle px-1"
        :aria-expanded="String(showImageTools)"
        @click="showImageTools = !showImageTools"
      >
        <v-icon x-small left>{{ showImageTools ? 'mdi-chevron-down' : 'mdi-chevron-right' }}</v-icon>
        Image tools
      </v-btn>
      <div v-if="showImageTools" class="image-tools-body mt-2 pa-3">
        <v-switch
          v-model="showImageColumn"
          dense
          hide-details
          label="Show Neko image & recreate column"
          class="ma-0 pa-0"
        />
        <Pull />
      </div>
    </div>
  </v-container>
</template>

<script lang="ts">
import { Component, Vue, Watch } from 'vue-property-decorator'
import { AxiosError } from 'axios'
import RoomsList from '@/components/RoomsList.vue'
import RoomsQuick from '@/components/RoomsQuick.vue'
import RoomsCreate from '@/components/RoomsCreate.vue'
import Pull from '@/components/Pull.vue'
import Profiles from '@/components/Profiles.vue'
import { RoomEntry } from '@/api/index'

@Component({
  components: {
    RoomsList,
    RoomsQuick,
    RoomsCreate,
    Pull,
    Profiles,
  }
})
export default class Home extends Vue {
  public loading = false
  public dialog = false
  public showImageTools = false
  public showImageColumn = false

  public interval!: number
  public autoRefresh = 0
  public autoRefreshItems = [
    { text: 'Off', value: -1 },
    { text: 'Live', value: 0 },
    { text: '5s', value: 5 },
    { text: '10s', value: 10 },
    { text: '30s', value: 30 },
    { text: '60s', value: 60 },
  ]

  get configConnections() {
    return this.$store.state.roomsConfig.connections
  }

  get gaugeSize() {
    return this.$vuetify?.breakpoint?.xsOnly ? 80 : 100
  }

  get gaugeWidth() {
    return this.$vuetify?.breakpoint?.xsOnly ? 10 : 15
  }

  get usedConnections() {
    // eslint-disable-next-line
    return this.$store.state.rooms.reduce((sum: number, { max_connections }: RoomEntry) => sum + (max_connections || 1/* 0 when using mux */), 0)
  }

  async LoadRooms() {
    // do not load config if document is hidden
    if (document.hidden) return

    this.loading = true

    try {
      await this.$store.dispatch('ROOMS_LOAD')
    } catch(e) {
      const response = (e as AxiosError).response
      if (response) {
        console.error('Server error', response.data)
      } else {
        console.error('Network error', String(e))
      }
    } finally {
      this.loading = false
    }
  }

  @Watch('autoRefresh', { immediate: true })
  onAutoRefresh() {
    if (this.interval) {
      window.clearInterval(this.interval)
    }
  
    if (this.autoRefresh > 0) {
      this.sseClose()
      this.interval = window.setInterval(this.LoadRooms, this.autoRefresh * 1000)
    } else if (this.autoRefresh == 0) {
      this.sseStart()
    }
  }

  async mounted() {
    try {
      await this.$store.dispatch('ROOMS_CONFIG')
    } catch(e) {
      const response = (e as AxiosError).response
      if (response) {
        console.error('Server error', response.data)
      } else {
        console.error('Network error', String(e))
      }
    }

    await this.LoadRooms()
  }

  beforeDestroy() {
    this.autoRefresh = -1
  }

  sse: EventSource | null = null
  sseIsOpen = false
  sseReconnBackoff = 1000
  sseReconnRetries = 0
  
  async sseStart(reconnect = false) {
    if (!reconnect) {
      this.sseIsOpen = true
    }

    if (this.sse) {
      this.sse.close()
    }

    this.sse = await this.$store.dispatch('EVENTS_SSE') as EventSource
    this.sseReconnRetries++

    this.sse.addEventListener('rooms', (e) => {
      console.log('SSE rooms', e)
      this.LoadRooms()
    })
  
    this.sse.addEventListener('error', (e: Event) => {
      console.log('SSE error', e)

      // if is closed, don't try to reconnect
      if (!this.sseIsOpen) return

      const wait = this.sseReconnBackoff + 100 * this.sseReconnRetries

      // try to reconnect
      setTimeout(() => {
        this.sseStart(true)
      }, wait)

      console.log('SSE error, trying to reconnect in ' + wait + 'ms')
    })

    this.sse.addEventListener('message', (e: Event) => {
      console.log('SSE message', e)
    })

    this.sse.addEventListener('open', (e: Event) => {
      console.log('SSE opened', e)
    })
  }

  sseClose() {
    if (this.sse) {
      this.sse.close()
    }
    this.sse = null
    this.sseIsOpen = false
  }
}
</script>

<style scoped>
.auto-refresh-select {
  width: 110px;
  flex: 0 0 110px;
}
.home-actions {
  gap: 8px 10px;
}
.image-tools {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
}
.image-tools-toggle {
  text-transform: none;
  letter-spacing: normal;
  opacity: 0.72;
}
.image-tools-body {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 12px 16px;
  width: 100%;
  border-radius: 6px;
  border: 1px solid rgba(255, 255, 255, 0.1);
  background: rgba(255, 255, 255, 0.02);
}
</style>
