<script lang="ts">
  import { ArrowUpRight, X } from 'lucide-svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import WatchArchiveView from '$lib/components/account/WatchArchiveView.svelte';
  import { i18n } from '$lib/i18n/index.svelte';
  import { getUserInitials } from '$lib/media';
  import type { UserListItem, UserStateSummary } from '$lib/types';

  let {
    open,
    userItem,
    onClose,
    onSummaryChange
  }: {
    open: boolean;
    userItem: UserListItem | null;
    onClose: () => void;
    onSummaryChange?: (userId: string, summary: UserStateSummary) => void;
  } = $props();

  let drawerEl = $state<HTMLDivElement | null>(null);
  let liveSummary = $state<{ userId: string; summary: UserStateSummary } | null>(null);

  const activeSummary = $derived.by(() => {
    if (!userItem) return null;
    if (liveSummary && liveSummary.userId === userItem.user.id) {
      return liveSummary.summary;
    }
    return userItem.state_summary ?? null;
  });

  const displayName = $derived(
    userItem ? userItem.user.display_name || userItem.user.username : ''
  );

  const initials = $derived(
    userItem ? getUserInitials(userItem.user.display_name, userItem.user.username) : 'R'
  );

  const detailHref = $derived(
    userItem ? `/admin/users/${encodeURIComponent(userItem.user.id)}` : '/admin/users'
  );

  $effect(() => {
    if (!open || !userItem || typeof document === 'undefined') return;
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = 'hidden';
    return () => {
      document.body.style.overflow = prevOverflow;
    };
  });

  function handleKeydown(e: KeyboardEvent) {
    if (!open || !userItem || e.key !== 'Escape' || e.defaultPrevented) return;
    // Allow nested confirmation dialogs inside WatchArchiveView to handle Escape first.
    if (drawerEl?.querySelector('[role="dialog"], [role="alertdialog"]')) {
      return;
    }
    onClose();
  }

  function handleSummaryChange(uid: string, summary: UserStateSummary) {
    liveSummary = { userId: uid, summary };
    onSummaryChange?.(uid, summary);
  }
</script>

<svelte:window onkeydown={handleKeydown} />

{#if open && userItem}
  {@const activeUser = userItem}
  <div
    bind:this={drawerEl}
    class="fixed inset-0 z-50 flex justify-end"
    role="dialog"
    aria-modal="true"
    aria-label={`${displayName} · ${i18n.t('users.watchHistory')}`}
  >
    <button
      type="button"
      aria-label={i18n.t('common.closeDrawer')}
      onclick={onClose}
      class="fixed inset-0 bg-zinc-950/35 backdrop-blur-[3px] transition-opacity dark:bg-black/60"
    ></button>

    <aside
      class="glass-sheet relative z-10 flex h-full w-full max-w-5xl flex-col overflow-hidden border-l sm:m-3 sm:h-[calc(100vh-1.5rem)] sm:rounded-2xl"
    >
      <header
        class="flex flex-wrap items-center justify-between gap-3 border-b border-zinc-200/70 px-5 py-4 sm:px-6 dark:border-white/[0.08]"
      >
        <div class="flex min-w-0 flex-1 items-center gap-3.5">
          <div
            class="flex h-10 w-10 shrink-0 items-center justify-center rounded-xl border border-zinc-200/80 bg-zinc-950 text-xs font-semibold tracking-tight text-zinc-50 dark:border-white/10 dark:bg-zinc-100 dark:text-zinc-950"
            aria-hidden="true"
          >
            {initials}
          </div>

          <div class="min-w-0 flex-1">
            <div class="flex flex-wrap items-center gap-x-2 gap-y-1">
              <h2 class="truncate text-[15px] font-semibold tracking-tight text-[var(--ps-text-primary)]">
                {displayName}
              </h2>
              <span class="truncate font-mono text-xs text-[var(--ps-text-secondary)]">
                @{activeUser.user.username}
              </span>
              <StatusBadge status={activeUser.user.role} showDot={false} />
              <StatusBadge status={activeUser.user.enabled ? 'enabled' : 'disabled'} />
            </div>
            <p class="tnum mt-0.5 truncate text-xs text-[var(--ps-text-secondary)]">
              {i18n.t('adminUsers.drawerSubtitle', {
                history: activeSummary?.history_count ?? 0,
                favorites: activeSummary?.favorites_count ?? 0
              })}
            </p>
          </div>
        </div>

        <div class="flex shrink-0 items-center gap-2">
          <a
            href={detailHref}
            onclick={onClose}
            class="ps-btn-secondary ps-focus h-8 px-3 text-xs"
          >
            <span>{i18n.t('adminUsers.openFullDetail')}</span>
            <ArrowUpRight class="h-3.5 w-3.5" />
          </a>

          <button
            type="button"
            onclick={onClose}
            aria-label={i18n.t('common.closeDrawer')}
            class="ps-btn-ghost ps-focus h-8 w-8 p-0"
          >
            <X class="h-4 w-4" />
          </button>
        </div>
      </header>

      <div class="flex-1 overflow-y-auto px-5 py-5 sm:px-6">
        {#key activeUser.user.id}
          <WatchArchiveView
            mode="admin"
            userId={activeUser.user.id}
            includeFavoritesTab={true}
            compactLayout={true}
            showHeader={false}
            onSummaryChange={(sum: UserStateSummary) => handleSummaryChange(activeUser.user.id, sum)}
          />
        {/key}
      </div>
    </aside>
  </div>
{/if}
