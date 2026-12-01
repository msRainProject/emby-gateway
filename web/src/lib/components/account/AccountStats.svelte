<script lang="ts">
  import { ArrowUpRight } from 'lucide-svelte';
  import { i18n } from '$lib/i18n/index.svelte';

  let {
    resumeCount,
    favoritesCount,
    devicesCount,
    upstreamsCount,
    loadingStats = false
  }: {
    resumeCount: number;
    favoritesCount: number;
    devicesCount: number;
    upstreamsCount: number;
    loadingStats?: boolean;
  } = $props();

  interface StatItem {
    key: string;
    label: string;
    value: number;
    href: string;
    isWatchStat: boolean;
  }

  const stats = $derived<StatItem[]>([
    {
      key: 'resume',
      label: i18n.t('ps.statResume'),
      value: resumeCount,
      href: '/account/history?tab=resume',
      isWatchStat: true
    },
    {
      key: 'favorites',
      label: i18n.t('ps.statFavorites'),
      value: favoritesCount,
      href: '/account/favorites',
      isWatchStat: true
    },
    {
      key: 'devices',
      label: i18n.t('ps.statDevices'),
      value: devicesCount,
      href: '/account/devices',
      isWatchStat: false
    },
    {
      key: 'upstreams',
      label: i18n.t('ps.statUpstreams'),
      value: upstreamsCount,
      href: '/account/devices#upstreams',
      isWatchStat: false
    }
  ]);
</script>

<section
  aria-label={i18n.t('ps.navOverview')}
  class="border-y border-[var(--ps-border)] py-4"
>
  <div
    class="grid grid-cols-2 gap-x-4 gap-y-4 sm:grid-cols-4 sm:gap-x-0 sm:gap-y-0 sm:divide-x sm:divide-[var(--ps-border)]"
  >
    {#each stats as stat, index (stat.key)}
      <a
        href={stat.href}
        class="group ps-focus flex flex-col justify-between gap-1.5 rounded-lg py-0.5 transition-colors {index === 0
          ? 'sm:pr-5'
          : index === stats.length - 1
            ? 'sm:pl-5'
            : 'sm:px-5'}"
      >
        <div class="flex h-[28px] items-end">
          {#if loadingStats && stat.isWatchStat}
            <span
              class="ps-skeleton inline-block h-[22px] w-11 rounded-md"
              aria-hidden="true"
            ></span>
          {:else}
            <span
              class="tnum text-[24px] leading-none font-semibold tracking-tight text-[var(--ps-text-primary)] sm:text-[26px]"
            >
              {stat.value}
            </span>
          {/if}
        </div>

        <span
          class="flex items-center gap-1 text-[12px] font-medium text-[var(--ps-text-secondary)] transition-colors group-hover:text-[var(--ps-text-primary)]"
        >
          <span class="truncate">{stat.label}</span>
          <ArrowUpRight
            class="h-3 w-3 shrink-0 -translate-x-0.5 text-[var(--ps-text-tertiary)] opacity-0 transition-all duration-150 group-hover:translate-x-0 group-hover:text-[var(--ps-text-primary)] group-hover:opacity-100 group-focus-visible:translate-x-0 group-focus-visible:opacity-100"
          />
        </span>
      </a>
    {/each}
  </div>
</section>
