<template>
  <v-app>
    <v-app-bar
      app
      color="indigo"
      dark
    >
      <div class="text-no-wrap flex-shrink-0">
        neko-rooms
      </div>

      <v-spacer></v-spacer>

      <form v-if="auth.mode === 'form' || auth.mode === 'oidc'" :action="auth.logout_url" method="post" class="ml-1 ml-sm-4 flex-shrink-0">
        <v-btn type="submit" text class="px-2 px-sm-4">Sign out</v-btn>
      </form>
    </v-app-bar>

    <v-main>
      <Home />
    </v-main>
  </v-app>
</template>

<script lang="ts">
import { Vue, Component, Prop } from 'vue-property-decorator'
import Home from './views/Home.vue'
import { ManagerAuthStatus } from './auth'

@Component({
  components: {
    Home,
  }
})
export default class App extends Vue {
  @Prop({ required: true }) readonly auth!: ManagerAuthStatus

  created() {
    this.$vuetify.theme.dark = true
  }
}
</script>
