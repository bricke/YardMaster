<script>
  import Card from './Card.svelte'
  import ErrorBox from './ErrorBox.svelte'
  import { api } from '../api.js'

  let { candidate, onapplied } = $props()
  let preview = $state(null)
  let checking = $state(false)
  let applying = $state(false)
  let result = $state(null)
  let error = $state('')

  async function check() {
    checking = true
    error = ''
    try {
      preview = await api.post('/api/admin/deployment/preview', candidate)
    } catch (e) {
      error = e
    }
    checking = false
  }

  // Re-check whenever the candidate's content changes. A successful apply reloads the
  // page's config, which changes the candidate without changing the deployment, so its result is
  // kept: it shows for as long as the check finds nothing new to apply.
  let lastKey = ''
  let timer
  $effect(() => {
    const key = JSON.stringify(candidate)
    if (key === lastKey) return
    lastKey = key
    preview = null
    if (!result?.ok) result = null
    clearTimeout(timer)
    timer = setTimeout(check, 400)
  })

  async function apply() {
    applying = true
    error = ''
    result = null
    try {
      result = await api.post('/api/admin/deployment/apply', candidate)
      onapplied?.()
      check()
    } catch (e) {
      result = { ok: false, reason: e.message }
    }
    applying = false
  }
</script>

<Card title="Review and apply">
  {#snippet actions()}<button class="btn small" onclick={check} disabled={checking}>{checking ? 'Checking…' : 'Check again'}</button>{/snippet}
  <div class="stack">
    <ErrorBox {error} />
    {#if !preview}
      <p class="muted">Checking the deployment…</p>
    {:else if preview.errors}
      <div class="alert critical"><strong>Can't apply yet.</strong>{'\n'}{preview.errors}</div>
    {:else if !preview.changed}
      {#if result?.ok}
        <div class="alert good">✓ Deployment applied.</div>
      {:else}
        <div class="alert good">✓ Valid, and identical to the running config. Nothing to apply.</div>
      {/if}
    {:else}
      <div class="alert good">✓ Deployment validated.</div>
      <div>
        <p class="label">Changes against the running config</p>
        <div class="diff" aria-label="Config changes">
          {#each preview.diff as l}<div class:add={l.op === '+'} class:del={l.op === '-'}>{l.op} {l.text}</div>{/each}
        </div>
      </div>
      <div class="row">
        <button class="btn primary" onclick={apply} disabled={applying}>{applying ? 'Applying…' : 'Apply config'}</button>
      </div>
    {/if}

    {#if result?.warning}
      <div class="alert warning">{result.warning}</div>
    {:else if result && !result.ok}
      <div class="alert critical">{result.reason}</div>
    {/if}
  </div>
</Card>
