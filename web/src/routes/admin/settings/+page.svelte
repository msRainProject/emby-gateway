<script lang="ts">
  import { onMount } from 'svelte';
  import { Loader2, Save, Shield, Tv } from 'lucide-svelte';
  import CopyButton from '$lib/components/CopyButton.svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import { api } from '$lib/api';
  import { parseMultilineList } from '$lib/format';
  import { i18n, type MessageKey } from '$lib/i18n/index.svelte';
  import { auth } from '$lib/stores/auth.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type { TransportDefaultMode } from '$lib/types';

  let loading = $state(true);
  let errorMsg = $state<string | null>(null);
  let saving = $state(false);
  let saveError = $state<string | null>(null);

  let serverName = $state('');
  let publicUrl = $state('');
  let trustedProxiesText = $state('');
  let maskLogIps = $state(true);
  let transportDefaultMode = $state<TransportDefaultMode>('auto');
  let transportDisabledClientsText = $state('');

  type ClientKey = 'infuse' | 'senplayer' | 'vidhub' | 'fileball' | 'emby';
  let activeClient = $state<ClientKey>('infuse');

  const resolvedEndpoint = $derived.by(() => {
    const trimmed = publicUrl.trim().replace(/\/+$/, '');
    if (trimmed) return trimmed;
    if (auth.embyEndpoint) return auth.embyEndpoint;
    if (typeof window !== 'undefined') return window.location.origin;
    return 'https://relay.example.com';
  });

  const clientGuideKeys: Record<
    ClientKey,
    { nameKey: MessageKey; stepKeys: [MessageKey, MessageKey, MessageKey]; noteKey: MessageKey }
  > = {
    infuse: {
      nameKey: 'settings.guide.infuse.name',
      stepKeys: [
        'settings.guide.infuse.step1',
        'settings.guide.infuse.step2',
        'settings.guide.infuse.step3'
      ],
      noteKey: 'settings.guide.infuse.note'
    },
    senplayer: {
      nameKey: 'settings.guide.senplayer.name',
      stepKeys: [
        'settings.guide.senplayer.step1',
        'settings.guide.senplayer.step2',
        'settings.guide.senplayer.step3'
      ],
      noteKey: 'settings.guide.senplayer.note'
    },
    vidhub: {
      nameKey: 'settings.guide.vidhub.name',
      stepKeys: [
        'settings.guide.vidhub.step1',
        'settings.guide.vidhub.step2',
        'settings.guide.vidhub.step3'
      ],
      noteKey: 'settings.guide.vidhub.note'
    },
    fileball: {
      nameKey: 'settings.guide.fileball.name',
      stepKeys: [
        'settings.guide.fileball.step1',
        'settings.guide.fileball.step2',
        'settings.guide.fileball.step3'
      ],
      noteKey: 'settings.guide.fileball.note'
    },
    emby: {
      nameKey: 'settings.guide.emby.name',
      stepKeys: [
        'settings.guide.emby.step1',
        'settings.guide.emby.step2',
        'settings.guide.emby.step3'
      ],
      noteKey: 'settings.guide.emby.note'
    }
  };

  async function loadSettings() {
    loading = true;
    errorMsg = null;
    try {
      const s = await api.getSettings();
      serverName = s.server_name || 'Relay';
      publicUrl = s.public_url || '';
      trustedProxiesText = (s.trusted_proxies ?? []).join('\n');
      maskLogIps = Boolean(s.mask_log_ips);
      transportDefaultMode = (s.transport_default_mode as TransportDefaultMode) || 'auto';
      transportDisabledClientsText = (s.transport_disabled_clients ?? []).join('\n');
    } catch (err) {
      errorMsg = err instanceof Error ? err.message : i18n.t('settings.errorFallback');
    } finally {
      loading = false;
    }
  }

  async function handleSave(e: SubmitEvent) {
    e.preventDefault();
    saving = true;
    saveError = null;
    try {
      const updated = await api.updateSettings({
        server_name: serverName.trim() || 'Relay',
        public_url: publicUrl.trim(),
        trusted_proxies: parseMultilineList(trustedProxiesText),
        mask_log_ips: maskLogIps,
        transport_default_mode: transportDefaultMode,
        transport_disabled_clients: parseMultilineList(transportDisabledClientsText)
      });
      serverName = updated.server_name;
      publicUrl = updated.public_url;
      trustedProxiesText = (updated.trusted_proxies ?? []).join('\n');
      maskLogIps = updated.mask_log_ips;
      transportDefaultMode = (updated.transport_default_mode as TransportDefaultMode) || 'auto';
      transportDisabledClientsText = (updated.transport_disabled_clients ?? []).join('\n');
      auth.serverName = updated.server_name;
      auth.publicUrl = updated.public_url;
      toast.success(i18n.t('settings.toastSaved'));
    } catch (err) {
      saveError = err instanceof Error ? err.message : i18n.t('settings.errSave');
    } finally {
      saving = false;
    }
  }

  onMount(() => {
    void loadSettings();
  });
</script>

<div class="space-y-5">
  <div>
    <h2 class="text-base font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
      {i18n.t('settings.title')}
    </h2>
    <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
      {i18n.t('settings.subtitle')}
    </p>
  </div>

  {#if loading}
    <div class="surface-card">
      <StatePanel state="loading" title={i18n.t('settings.loadingTitle')} />
    </div>
  {:else if errorMsg}
    <div class="surface-card">
      <StatePanel
        state="error"
        title={i18n.t('settings.errorTitle')}
        description={errorMsg}
        onRetry={loadSettings}
      />
    </div>
  {:else}
    <div class="grid grid-cols-1 gap-5 xl:grid-cols-12">
      <!-- Gateway Settings Form -->
      <form onsubmit={handleSave} class="surface-card space-y-4 p-5 xl:col-span-7">
        <div class="flex items-center gap-2 border-b border-zinc-200/70 pb-3 dark:border-zinc-800">
          <Shield class="h-4 w-4 text-zinc-500" />
          <h3 class="text-xs font-semibold uppercase tracking-wider text-zinc-600 dark:text-zinc-400">
            {i18n.t('settings.policySection')}
          </h3>
        </div>

        {#if saveError}
          <div class="rounded-xl border border-rose-500/25 bg-rose-500/8 px-3.5 py-2.5 text-xs break-words text-rose-700 dark:text-rose-300">
            {saveError}
          </div>
        {/if}

        <div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
          <div>
            <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="set-name">
              {i18n.t('settings.serverName')}
            </label>
            <input
              id="set-name"
              class="input-field"
              bind:value={serverName}
              placeholder="Relay"
              required
            />
          </div>

          <div>
            <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="set-url">
              {i18n.t('settings.publicUrl')}
            </label>
            <input
              id="set-url"
              type="url"
              class="input-field font-mono"
              bind:value={publicUrl}
              placeholder="https://relay.example.com"
            />
          </div>
        </div>

        <div>
          <label class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="set-proxies">
            {i18n.t('settings.trustedProxies')}
          </label>
          <textarea
            id="set-proxies"
            rows="4"
            class="input-field font-mono text-xs"
            bind:value={trustedProxiesText}
            placeholder="127.0.0.1/32&#10;::1/128&#10;10.0.0.0/8"
          ></textarea>
          <p class="mt-1.5 text-[11px] leading-relaxed text-zinc-500 dark:text-zinc-400">
            {i18n.t('settings.trustedProxiesHelpBefore')}
            <code class="font-mono">X-Forwarded-For</code> /
            <code class="font-mono">X-Real-IP</code> /
            <code class="font-mono">Forwarded</code>
            {i18n.t('settings.trustedProxiesHelpAfter')}
          </p>
        </div>

        <label class="flex items-start gap-2.5 rounded-xl border border-zinc-200/80 bg-zinc-50/70 p-3 text-xs dark:border-zinc-800 dark:bg-zinc-900/50">
          <input type="checkbox" bind:checked={maskLogIps} class="mt-0.5 rounded border-zinc-300" />
          <span>
            <strong class="block font-medium text-zinc-900 dark:text-zinc-100">
              {i18n.t('settings.maskLogIps')}
            </strong>
            <span class="text-zinc-500 dark:text-zinc-400">
              {i18n.t('settings.maskLogIpsDesc')}
            </span>
          </span>
        </label>

        <!-- Global Video Transport Policy -->
        <div class="space-y-3 rounded-xl border border-zinc-200/80 bg-zinc-50/60 p-3.5 dark:border-zinc-800 dark:bg-zinc-900/40">
          <h4 class="text-xs font-semibold tracking-tight text-zinc-900 dark:text-zinc-100">
            {i18n.t('transport.settingsTitle')}
          </h4>

          <div>
            <label
              class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300"
              for="set-transport-mode"
            >
              {i18n.t('transport.settingsDefaultMode')}
            </label>
            <select
              id="set-transport-mode"
              class="input-field text-xs"
              bind:value={transportDefaultMode}
            >
              <option value="auto">{i18n.t('transport.modeAuto')}</option>
              <option value="redirect">{i18n.t('transport.modeRedirect')}</option>
              <option value="proxy">{i18n.t('transport.modeProxy')}</option>
            </select>
            <p class="mt-1 text-[11px] leading-relaxed text-zinc-500 dark:text-zinc-400">
              {i18n.t('transport.settingsDefaultHint')}
            </p>
          </div>

          <div>
            <label
              class="mb-1.5 block text-xs font-medium text-zinc-700 dark:text-zinc-300"
              for="set-disabled-clients"
            >
              {i18n.t('transport.settingsDisabledClients')}
            </label>
            <textarea
              id="set-disabled-clients"
              rows="2"
              class="input-field font-mono text-xs"
              bind:value={transportDisabledClientsText}
              placeholder={i18n.t('transport.settingsDisabledClientsPlaceholder')}
            ></textarea>
            <p class="mt-1 text-[11px] leading-relaxed text-zinc-500 dark:text-zinc-400">
              {i18n.t('transport.settingsDisabledClientsHint')}
            </p>
          </div>
        </div>

        <div class="flex justify-end pt-1">
          <button type="submit" class="btn-primary" disabled={saving}>
            {#if saving}
              <Loader2 class="h-3.5 w-3.5 animate-spin" />
              <span>{i18n.t('common.saving')}</span>
            {:else}
              <Save class="h-3.5 w-3.5" />
              <span>{i18n.t('settings.saveBtn')}</span>
            {/if}
          </button>
        </div>
      </form>

      <!-- Client Setup Guide -->
      <section class="surface-card flex flex-col justify-between p-5 xl:col-span-5">
        <div class="space-y-4">
          <div class="flex items-center gap-2 border-b border-zinc-200/70 pb-3 dark:border-zinc-800">
            <Tv class="h-4 w-4 text-zinc-500" />
            <h3 class="text-xs font-semibold uppercase tracking-wider text-zinc-600 dark:text-zinc-400">
              {i18n.t('settings.guideTitle')}
            </h3>
          </div>

          <div>
            <p class="mb-1.5 text-xs font-medium text-zinc-700 dark:text-zinc-300">
              {i18n.t('settings.endpointLabel')}
            </p>
            <div class="flex items-center gap-2 rounded-xl border border-zinc-200/80 bg-zinc-50 px-3 py-2 dark:border-zinc-800 dark:bg-zinc-900/60">
              <code class="flex-1 truncate font-mono text-xs text-zinc-900 dark:text-zinc-100">
                {resolvedEndpoint}
              </code>
              <CopyButton text={resolvedEndpoint} compact />
            </div>
            <p class="mt-1.5 text-[11px] text-zinc-500 dark:text-zinc-400">
              {i18n.t('settings.endpointPrefixNoteBefore')}<code class="font-mono">/</code>{i18n.t('settings.endpointPrefixNoteMid')}
              <code class="font-mono">/emby</code>
              {i18n.t('settings.endpointPrefixNoteAfter')}
            </p>
          </div>

          <!-- Client selector pills -->
          <div class="glass-pill flex flex-wrap gap-1 rounded-xl p-1 text-xs font-medium">
            {#each [
              { id: 'infuse', label: 'Infuse' },
              { id: 'senplayer', label: 'SenPlayer' },
              { id: 'vidhub', label: 'VidHub' },
              { id: 'fileball', label: 'Fileball' },
              { id: 'emby', label: i18n.t('settings.clientEmbyTab') }
            ] as c (c.id)}
              <button
                type="button"
                onclick={() => (activeClient = c.id as ClientKey)}
                class="cursor-pointer rounded-lg px-2.5 py-1 transition-all {activeClient === c.id
                  ? 'bg-white text-zinc-950 shadow-xs dark:bg-zinc-800 dark:text-zinc-50'
                  : 'text-zinc-500 hover:text-zinc-800 dark:text-zinc-400 dark:hover:text-zinc-200'}"
              >
                {c.label}
              </button>
            {/each}
          </div>

          <div class="space-y-2.5">
            <p class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
              {i18n.t('settings.connectingWith', {
                name: i18n.t(clientGuideKeys[activeClient].nameKey)
              })}
            </p>
            <ol class="list-decimal space-y-1.5 pl-4 text-xs leading-relaxed text-zinc-600 dark:text-zinc-400">
              {#each clientGuideKeys[activeClient].stepKeys as stepKey (stepKey)}
                <li>{i18n.t(stepKey)}</li>
              {/each}
            </ol>
            <p class="rounded-lg border border-zinc-200/80 bg-zinc-50/70 px-3 py-2 text-[11px] text-zinc-600 dark:border-zinc-800 dark:bg-zinc-900/50 dark:text-zinc-400">
              {i18n.t(clientGuideKeys[activeClient].noteKey)}
            </p>
          </div>
        </div>
      </section>
    </div>
  {/if}
</div>
