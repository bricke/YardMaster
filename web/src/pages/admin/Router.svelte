<script>
  import PageHeader from '../../lib/components/PageHeader.svelte'
  import Card from '../../lib/components/Card.svelte'
  import StatusBadge from '../../lib/components/StatusBadge.svelte'
  import ErrorBox from '../../lib/components/ErrorBox.svelte'
  import { api } from '../../lib/api.js'
  import { isoTime } from '../../lib/format.js'

  let data = $state(null)
  let error = $state('')

  async function load() {
    try {
      data = await api.get('/api/admin/router')
      error = ''
    } catch (e) {
      error = e
    }
  }
  $effect(() => {
    load()
    const timer = setInterval(load, 5000)
    return () => clearInterval(timer)
  })
</script>

<PageHeader title="Router health" />
<ErrorBox {error} />
{#if data}
  <Card>
    <table class="data">
      <tbody>
        <tr><td>Status</td><td><StatusBadge status={data.state} /></td></tr>
        <tr><td>Switchyard</td><td><code>{data.version}</code></td></tr>
        <tr><td>Backend</td><td><code>{data.backend}</code></td></tr>
        {#if data.state === 'up'}
          <tr><td>Deployment applied</td><td>{isoTime(data.applied_at)}</td></tr>
        {/if}
      </tbody>
    </table>
  </Card>
  <Card title="Provider attempts since startup">
    <table class="data">
      <thead><tr><th>Target</th><th>Attempts</th><th>Failures</th><th>Served</th></tr></thead>
      <tbody>
        {#each Object.entries(data.targets ?? {}) as [name, counters]}
          <tr><td><code>{name}</code></td><td>{counters.attempts}</td><td>{counters.failures}</td><td>{counters.served}</td></tr>
        {:else}
          <tr><td colspan="4">No provider attempts yet.</td></tr>
        {/each}
      </tbody>
    </table>
  </Card>
{/if}
