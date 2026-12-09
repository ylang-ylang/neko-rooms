<template>
  <v-app>
    <v-app-bar
      app
      color="indigo"
      dark
    >
      <div class="text-no-wrap flex-shrink-0">
        <a href="https://github.com/m1k1o/neko-rooms" style="text-decoration: none; color:white">neko-rooms</a>
      </div>

      <v-spacer></v-spacer>

      <div class="d-none d-sm-inline text-no-wrap">
        by <a href="https://m1k1o.net" style="text-decoration: none; color:white">m1k1o</a>
      </div>

      <span v-if="auth.authenticated && auth.username" class="app-bar-user ml-2 ml-sm-4">{{ auth.username }}</span>
      <form v-if="auth.mode === 'form'" :action="auth.logout_url" method="post" class="ml-1 ml-sm-4 flex-shrink-0">
        <v-btn type="submit" text class="px-2 px-sm-4">Sign out</v-btn>
      </form>
    </v-app-bar>

    <v-main>
      <Home />
    </v-main>

    <v-footer app>
      <span>&copy; {{ new Date().getFullYear() }}</span>
      <v-spacer></v-spacer>
      <div>
        based on <a href="https://github.com/m1k1o/neko" style="text-decoration: none; color:white">n.eko</a>
      </div>
    </v-footer>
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

<style scoped>
.app-bar-user {
  min-width: 0;
  max-width: 10rem;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
</style>
