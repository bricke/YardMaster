<script>
  // Router state as icon + label + colour, never colour alone.
  let { status } = $props()
  const look = {
    up: ['good', '●', 'Router up'],
    down: ['critical', '✕', 'Router down'],
    not_configured: ['warning', '○', 'Not configured'],
  }
  const [kind, icon, label] = $derived(look[status] || ['', '?', 'Router status unknown'])
</script>

<span class="chip {kind}" title="Status of the LLM router"><span aria-hidden="true">{icon}</span>{label}</span>
