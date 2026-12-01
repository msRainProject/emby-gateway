<script lang="ts">
  import { i18n } from '$lib/i18n/index.svelte';

  type Tone = 'emerald' | 'amber' | 'rose' | 'neutral' | 'sky';

  let {
    status,
    label,
    showDot = true
  }: {
    status: string;
    label?: string;
    showDot?: boolean;
  } = $props();

  const meta = $derived.by((): { tone: Tone; text: string } => {
    const normalized = (status || 'unknown').toLowerCase();
    switch (normalized) {
      case 'online':
        return { tone: 'emerald', text: i18n.t('status.online') };
      case 'verified':
        return { tone: 'emerald', text: i18n.t('status.verified') };
      case 'authorized':
        return { tone: 'emerald', text: i18n.t('status.authorized') };
      case 'active':
        return { tone: 'emerald', text: i18n.t('status.active') };
      case 'ok':
      case 'passed':
        return { tone: 'emerald', text: i18n.t('status.passed') };
      case 'enabled':
        return { tone: 'emerald', text: i18n.t('status.enabled') };
      case 'allowed':
        return { tone: 'emerald', text: i18n.t('status.allowed') };
      case 'degraded':
        return { tone: 'amber', text: i18n.t('status.degraded') };
      case 'unverified':
        return { tone: 'amber', text: i18n.t('status.unverified') };
      case 'pending':
        return { tone: 'amber', text: i18n.t('status.pending') };
      case 'reserved':
        return { tone: 'amber', text: i18n.t('status.reserved') };
      case 'paused':
        return { tone: 'amber', text: i18n.t('status.paused') };
      case 'skipped':
        return { tone: 'amber', text: i18n.t('status.skipped') };
      case 'warn':
      case 'warning':
        return { tone: 'amber', text: i18n.t('status.warn') };
      case 'token_expired':
        return { tone: 'amber', text: i18n.t('status.token_expired') };
      case 'offline':
        return { tone: 'rose', text: i18n.t('status.offline') };
      case 'rejected':
        return { tone: 'rose', text: i18n.t('status.rejected') };
      case 'unauthorized':
        return { tone: 'rose', text: i18n.t('status.unauthorized') };
      case 'revoked':
        return { tone: 'rose', text: i18n.t('status.revoked') };
      case 'blocked':
        return { tone: 'rose', text: i18n.t('status.blocked') };
      case 'auth_failed':
        return { tone: 'rose', text: i18n.t('status.auth_failed') };
      case 'error':
      case 'failed':
        return { tone: 'rose', text: i18n.t('status.error') };
      case 'interrupted':
        return { tone: 'rose', text: i18n.t('status.interrupted') };
      case 'terminated':
        return { tone: 'neutral', text: i18n.t('status.terminated') };
      case 'stopped':
        return { tone: 'neutral', text: i18n.t('status.stopped') };
      case 'expired':
        return { tone: 'neutral', text: i18n.t('status.expired') };
      case 'disabled':
        return { tone: 'neutral', text: i18n.t('status.disabled') };
      case 'not_applicable':
        return { tone: 'neutral', text: i18n.t('status.not_applicable') };
      case 'unknown':
        return { tone: 'neutral', text: i18n.t('status.unknown') };
      case 'local_tracked':
        return { tone: 'neutral', text: i18n.t('status.local_tracked') };
      case 'info':
        return { tone: 'sky', text: i18n.t('status.info') };
      case 'admin':
        return { tone: 'neutral', text: i18n.t('status.admin') };
      case 'user':
        return { tone: 'neutral', text: i18n.t('status.user') };
      case 'indexed':
      case 'completed':
        return { tone: 'emerald', text: i18n.t('status.indexed') };
      case 'syncing':
        return { tone: 'sky', text: i18n.t('status.syncing') };
      case 'partial':
        return { tone: 'amber', text: i18n.t('status.partial') };
      case 'not_indexed':
      case 'unindexed':
        return { tone: 'neutral', text: i18n.t('status.not_indexed') };
      case 'mapped':
        return { tone: 'emerald', text: i18n.t('status.mapped') };
      case 'unmapped':
        return { tone: 'amber', text: i18n.t('status.unmapped') };
      case 'ignored':
        return { tone: 'neutral', text: i18n.t('status.ignored') };
      case 'hidden':
        return { tone: 'amber', text: i18n.t('status.hidden') };
      case 'supported':
        return { tone: 'emerald', text: i18n.t('status.supported') };
      case 'conditional':
        return { tone: 'amber', text: i18n.t('status.conditional') };
      case 'unsupported':
        return { tone: 'neutral', text: i18n.t('status.unsupported') };
      case 'redirect_blocked':
        return { tone: 'amber', text: i18n.t('transport.statusRedirectBlocked') };
      case 'origin_direct':
        return { tone: 'neutral', text: i18n.t('transport.statusOriginDirect') };
      case 'cdn_redirect':
        return { tone: 'emerald', text: i18n.t('transport.runtimeCDN') };
      case 'direct':
        return { tone: 'sky', text: i18n.t('transport.runtimeDirect') };
      case 'proxy':
        return { tone: 'neutral', text: i18n.t('transport.runtimeProxy') };

      default:
        return {
          tone: 'neutral',
          text: normalized
            .split('_')
            .map((w) => (w ? w[0].toUpperCase() + w.slice(1) : ''))
            .join(' ')
        };
    }
  });

  const toneClasses: Record<Tone, { badge: string; dot: string }> = {
    emerald: {
      badge:
        'bg-emerald-500/10 text-emerald-700 border-emerald-500/20 dark:bg-emerald-500/12 dark:text-emerald-400 dark:border-emerald-500/20',
      dot: 'bg-emerald-500 dark:bg-emerald-400'
    },
    amber: {
      badge:
        'bg-amber-500/10 text-amber-700 border-amber-500/25 dark:bg-amber-500/12 dark:text-amber-400 dark:border-amber-500/22',
      dot: 'bg-amber-500 dark:bg-amber-400'
    },
    rose: {
      badge:
        'bg-rose-500/10 text-rose-700 border-rose-500/22 dark:bg-rose-500/12 dark:text-rose-400 dark:border-rose-500/22',
      dot: 'bg-rose-500 dark:bg-rose-400'
    },
    sky: {
      badge:
        'bg-sky-500/10 text-sky-700 border-sky-500/20 dark:bg-sky-500/12 dark:text-sky-400 dark:border-sky-500/20',
      dot: 'bg-sky-500 dark:bg-sky-400'
    },
    neutral: {
      badge:
        'bg-zinc-500/8 text-zinc-600 border-zinc-500/18 dark:bg-zinc-400/10 dark:text-zinc-400 dark:border-zinc-500/20',
      dot: 'bg-zinc-400 dark:bg-zinc-500'
    }
  };
</script>

<span
  class="inline-flex items-center gap-1.5 rounded-full border px-2 py-0.5 text-[11px] font-medium leading-4 whitespace-nowrap {toneClasses[
    meta.tone
  ].badge}"
>
  {#if showDot}
    <span class="h-1.5 w-1.5 rounded-full {toneClasses[meta.tone].dot}"></span>
  {/if}
  <span>{label ?? meta.text}</span>
</span>
