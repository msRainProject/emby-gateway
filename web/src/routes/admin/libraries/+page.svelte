<script lang="ts">
  import { onDestroy, onMount } from 'svelte';
  import {
    ArrowDown,
    ArrowUp,
    CheckSquare,
    ChevronDown,
    ChevronRight,
    Clapperboard,
    Compass,
    Eye,
    EyeOff,
    Film,
    Folder,
    Globe,
    GripVertical,
    Layers,
    Loader2,
    Mic,
    Pencil,
    Plus,
    Power,
    Radar,
    RefreshCw,
    RotateCcw,
    Search,
    Sparkles,
    Star,
    Trash2,
    Tv,
    Users,
    X
  } from 'lucide-svelte';
  import AggregatedMediaCard from '$lib/components/AggregatedMediaCard.svelte';
  import Modal from '$lib/components/Modal.svelte';
  import StatePanel from '$lib/components/StatePanel.svelte';
  import StatusBadge from '$lib/components/StatusBadge.svelte';
  import { api } from '$lib/api';
  import { formatRelativeTime } from '$lib/format';
  import { i18n, type MessageKey } from '$lib/i18n/index.svelte';
  import { toast } from '$lib/stores/toast.svelte';
  import type {
    AggregatedMediaItemView,
    LibrariesAdminOverview,
    LibraryMappingItemPayload,
    UnmappedLibraryView,
    User,
    VirtualLibraryOverview
  } from '$lib/types';

  const iconOptions = [
    { id: 'film', icon: Film },
    { id: 'tv', icon: Tv },
    { id: 'sparkles', icon: Sparkles },
    { id: 'compass', icon: Compass },
    { id: 'mic', icon: Mic },
    { id: 'clapperboard', icon: Clapperboard },
    { id: 'globe', icon: Globe },
    { id: 'star', icon: Star },
    { id: 'layers', icon: Layers },
    { id: 'folder', icon: Folder }
  ] as const;

  const iconComponentMap: Record<string, typeof Film> = {
    film: Film,
    tv: Tv,
    sparkles: Sparkles,
    compass: Compass,
    mic: Mic,
    clapperboard: Clapperboard,
    globe: Globe,
    star: Star,
    layers: Layers,
    folder: Folder
  };

  const categoryOptions: { value: string; labelKey: MessageKey; defaultCt: string; defaultIcon: string }[] = [
    { value: 'movies', labelKey: 'libraries.catMovies', defaultCt: 'movies', defaultIcon: 'film' },
    { value: 'tvshows', labelKey: 'libraries.catTvshows', defaultCt: 'tvshows', defaultIcon: 'tv' },
    { value: 'anime', labelKey: 'libraries.catAnime', defaultCt: 'mixed', defaultIcon: 'sparkles' },
    { value: 'documentary', labelKey: 'libraries.catDocumentary', defaultCt: 'mixed', defaultIcon: 'compass' },
    { value: 'variety', labelKey: 'libraries.catVariety', defaultCt: 'tvshows', defaultIcon: 'mic' },
    { value: 'custom', labelKey: 'libraries.catCustom', defaultCt: 'mixed', defaultIcon: 'folder' }
  ];

  const collectionTypeOptions: { value: string; labelKey: MessageKey }[] = [
    { value: 'movies', labelKey: 'libraries.ctMovies' },
    { value: 'tvshows', labelKey: 'libraries.ctTvshows' },
    { value: 'mixed', labelKey: 'libraries.ctMixed' },
    { value: 'boxsets', labelKey: 'libraries.ctBoxsets' },
    { value: 'music', labelKey: 'libraries.ctMusic' },
    { value: 'homevideos', labelKey: 'libraries.ctHomevideos' }
  ];

  let loading = $state(true);
  let refreshing = $state(false);
  let error = $state<string | null>(null);
  let activeTab = $state<'virtual' | 'aggregated'>('virtual');

  // Aggregated deduplicated media explorer state
  const MEDIA_PAGE_SIZE = 12;
  let mediaItems = $state<AggregatedMediaItemView[]>([]);
  let mediaTotal = $state(0);
  let mediaMultiTotal = $state(0);
  let mediaLoading = $state(false);
  let mediaLoadedOnce = $state(false);
  let mediaError = $state<string | null>(null);
  let mediaSearch = $state('');
  let mediaVLibFilter = $state('');
  let mediaTypeFilter = $state('');
  let mediaMultiOnly = $state(true);
  let mediaOffset = $state(0);
  let probingMediaIds = $state<string[]>([]);
  let probingVisible = $state(false);
  let probingVisibleDone = $state(0);
  let probingVisibleTotal = $state(0);
  let mediaLoadSeq = 0;
  let mediaSearchTimer: ReturnType<typeof setTimeout> | null = null;
  let isDestroyed = false;

  let overview = $state<LibrariesAdminOverview>({
    virtual_libraries: [],
    unmapped_libraries: [],
    ignored_libraries: []
  });
  let users = $state<User[]>([]);

  // Action busy flags
  let discoveringAll = $state(false);
  let syncingAll = $state(false);
  let syncingId = $state<string | null>(null);
  let savingMappings = $state(false);
  let reordering = $state(false);
  let showIgnored = $state(false);
  let confirmDeleteId = $state<string | null>(null);

  // Drag-and-drop state
  let draggingId = $state<string | null>(null);
  let dragOverId = $state<string | null>(null);

  // Batch selection for Unmapped Libraries
  let selectedUnmappedKeys = $state<string[]>([]);
  let batchTargetVLibId = $state('');

  // Create / Edit Modal state
  let modalOpen = $state(false);
  let editingLib = $state<VirtualLibraryOverview | null>(null);
  let formName = $state('');
  let formCategory = $state('custom');
  let formCollectionType = $state('mixed');
  let formIcon = $state('folder');
  let formEnabled = $state(true);
  let formHidden = $state(false);
  let formAllowedUserIds = $state<string[]>([]);
  let savingForm = $state(false);
  let formError = $state<string | null>(null);

  // Polling timer while any virtual library is syncing
  let pollTimer: ReturnType<typeof setInterval> | null = null;

  const isAnySyncing = $derived(
    overview.virtual_libraries.some((vl) => vl.index_status === 'syncing')
  );

  const summary = $derived.by(() => {
    const vlibs = overview.virtual_libraries;
    const enabledCount = vlibs.filter((v) => v.enabled && !v.hidden).length;
    const mappedCount = vlibs.reduce((sum, v) => sum + (v.mapped_count || 0), 0);
    const totalMappedItems = vlibs.reduce((sum, v) => sum + (v.total_mapped_items || 0), 0);
    const dedupedItems = vlibs.reduce((sum, v) => sum + (v.deduped_items || 0), 0);
    return {
      totalVirtual: vlibs.length,
      enabledVirtual: enabledCount,
      mappedUpstream: mappedCount,
      unmappedCount: overview.unmapped_libraries.length,
      totalMappedItems,
      dedupedItems
    };
  });

  function unmappedKey(u: UnmappedLibraryView): string {
    return `${u.upstream_id}::${u.upstream_library_id}`;
  }

  function resolveIcon(name: string) {
    return iconComponentMap[(name || '').toLowerCase()] ?? Folder;
  }

  function categoryLabel(cat: string): string {
    const match = categoryOptions.find((c) => c.value === cat);
    return match ? i18n.t(match.labelKey) : cat || i18n.t('libraries.catCustom');
  }

  function stopPolling() {
    if (pollTimer) {
      clearInterval(pollTimer);
      pollTimer = null;
    }
  }

  function syncPollingState() {
    if (isAnySyncing && !pollTimer) {
      pollTimer = setInterval(() => {
        void loadAll(true);
      }, 3000);
    } else if (!isAnySyncing && pollTimer) {
      stopPolling();
    }
  }

  $effect(() => {
    syncPollingState();
    return () => {
      stopPolling();
    };
  });

  async function loadAll(silent = false) {
    if (!silent) {
      if (loading) {
        error = null;
      } else {
        refreshing = true;
      }
    }
    try {
      const [libRes, usersRes] = await Promise.all([
        api.listVirtualLibraries(),
        users.length === 0 ? api.listUsers().catch(() => null) : Promise.resolve(null)
      ]);
      overview = {
        virtual_libraries: libRes?.virtual_libraries ?? [],
        unmapped_libraries: libRes?.unmapped_libraries ?? [],
        ignored_libraries: libRes?.ignored_libraries ?? []
      };
      if (usersRes?.items) {
        users = usersRes.items.map((item) => item.user);
      }
      // Prune stale selections after reload
      const validKeys = new Set(overview.unmapped_libraries.map(unmappedKey));
      selectedUnmappedKeys = selectedUnmappedKeys.filter((k) => validKeys.has(k));
      error = null;
    } catch (err) {
      const msg = err instanceof Error ? err.message : i18n.t('common.loadFailed');
      if (!silent) {
        error = msg;
      }
    } finally {
      loading = false;
      refreshing = false;
    }
  }

  async function loadAggregatedMedia(resetOffset = false) {
    if (resetOffset) {
      mediaOffset = 0;
    }
    const seq = ++mediaLoadSeq;
    mediaLoading = true;
    mediaError = null;
    try {
      const res = await api.listAggregatedMedia({
        q: mediaSearch.trim() || undefined,
        virtual_library_id: mediaVLibFilter || undefined,
        item_type: mediaTypeFilter || undefined,
        multi_only: mediaMultiOnly,
        limit: MEDIA_PAGE_SIZE,
        offset: mediaOffset
      });
      if (seq !== mediaLoadSeq) return;
      mediaItems = res?.items ?? [];
      mediaTotal = res?.total ?? 0;
      mediaMultiTotal = res?.multi_source_total ?? 0;
      mediaLoadedOnce = true;
    } catch (err) {
      if (seq !== mediaLoadSeq) return;
      mediaError = err instanceof Error ? err.message : i18n.t('common.loadFailed');
    } finally {
      if (seq === mediaLoadSeq) {
        mediaLoading = false;
      }
    }
  }

  function switchTab(tab: 'virtual' | 'aggregated') {
    activeTab = tab;
    if (tab === 'aggregated' && !mediaLoadedOnce) {
      void loadAggregatedMedia(true);
    }
  }

  function handleMediaSearchInput() {
    if (mediaSearchTimer) clearTimeout(mediaSearchTimer);
    mediaSearchTimer = setTimeout(() => {
      void loadAggregatedMedia(true);
    }, 300);
  }

  function addProbingId(id: string) {
    if (!probingMediaIds.includes(id)) {
      probingMediaIds = [...probingMediaIds, id];
    }
  }

  function removeProbingId(id: string) {
    probingMediaIds = probingMediaIds.filter((x) => x !== id);
  }

  async function handleProbeMediaItem(item: AggregatedMediaItemView) {
    if (probingMediaIds.includes(item.id)) return;
    addProbingId(item.id);
    try {
      const res = await api.probeAggregatedMedia(item.id);
      if (isDestroyed) return;
      if (res?.item) {
        mediaItems = mediaItems.map((it) => (it.id === res.item.id ? res.item : it));
        const ps = res.probe_summary;
        if (ps && ps.attempted > 0 && ps.succeeded === 0) {
          toast.error(
            i18n.t('libraries.mediaToastProbeFailed', {
              title: res.item.title,
              failed: ps.failed
            })
          );
        } else if (ps && ps.failed > 0) {
          toast.info(
            i18n.t('libraries.mediaToastProbePartial', {
              title: res.item.title,
              succeeded: ps.succeeded,
              attempted: ps.attempted
            })
          );
        } else {
          toast.success(i18n.t('libraries.mediaToastProbed', { title: res.item.title }));
        }
      }
    } catch (err) {
      if (!isDestroyed) {
        toast.error(err instanceof Error ? err.message : i18n.t('libraries.mediaErrProbe'));
      }
    } finally {
      removeProbingId(item.id);
    }
  }

  async function handleProbeVisibleMedia() {
    if (probingVisible) return;
    const targets = mediaItems.filter((it) => it.probed_count < it.upstream_count);
    const list = targets.length > 0 ? targets : mediaItems;
    if (list.length === 0) return;
    probingVisible = true;
    probingVisibleDone = 0;
    probingVisibleTotal = list.length;
    try {
      for (const item of list) {
        if (isDestroyed) break;
        addProbingId(item.id);
        try {
          const res = await api.probeAggregatedMedia(item.id);
          if (isDestroyed) break;
          if (res?.item) {
            mediaItems = mediaItems.map((it) => (it.id === res.item.id ? res.item : it));
          }
        } catch {
          // Continue remaining items if one item fails
        } finally {
          removeProbingId(item.id);
        }
        probingVisibleDone++;
      }
    } finally {
      probingVisible = false;
    }
  }

  onMount(() => {
    void loadAll();
    void api
      .listAggregatedMedia({ multi_only: true, limit: 1, offset: 0 })
      .then((res) => {
        if (res && !mediaLoadedOnce && !isDestroyed) {
          mediaMultiTotal = res.multi_source_total ?? 0;
        }
      })
      .catch(() => {});
  });

  onDestroy(() => {
    isDestroyed = true;
    stopPolling();
    if (mediaSearchTimer) {
      clearTimeout(mediaSearchTimer);
      mediaSearchTimer = null;
    }
  });

  function openCreateModal() {
    editingLib = null;
    formName = '';
    formCategory = 'custom';
    formCollectionType = 'mixed';
    formIcon = 'folder';
    formEnabled = true;
    formHidden = false;
    formAllowedUserIds = [];
    formError = null;
    modalOpen = true;
  }

  function openEditModal(vl: VirtualLibraryOverview) {
    editingLib = vl;
    formName = vl.name;
    formCategory = vl.media_category || 'custom';
    formCollectionType = vl.collection_type || 'mixed';
    formIcon = vl.icon || 'folder';
    formEnabled = vl.enabled;
    formHidden = vl.hidden;
    formAllowedUserIds = [...(vl.allowed_user_ids ?? [])];
    formError = null;
    modalOpen = true;
  }

  function handleCategoryChange(newCat: string) {
    formCategory = newCat;
    if (!editingLib) {
      const preset = categoryOptions.find((c) => c.value === newCat);
      if (preset) {
        formCollectionType = preset.defaultCt;
        formIcon = preset.defaultIcon;
      }
    }
  }

  function toggleAllowedUser(userId: string) {
    if (formAllowedUserIds.includes(userId)) {
      formAllowedUserIds = formAllowedUserIds.filter((id) => id !== userId);
    } else {
      formAllowedUserIds = [...formAllowedUserIds, userId];
    }
  }

  async function handleSaveModal(e: SubmitEvent) {
    e.preventDefault();
    const cleanName = formName.trim();
    if (!cleanName) return;

    savingForm = true;
    formError = null;
    try {
      if (editingLib) {
        await api.updateVirtualLibrary(editingLib.id, {
          name: cleanName,
          media_category: formCategory,
          collection_type: formCollectionType,
          icon: formIcon,
          enabled: formEnabled,
          hidden: formHidden,
          allowed_user_ids: formAllowedUserIds
        });
        toast.success(i18n.t('libraries.toastUpdated', { name: cleanName }));
      } else {
        await api.createVirtualLibrary({
          name: cleanName,
          media_category: formCategory,
          collection_type: formCollectionType,
          icon: formIcon,
          enabled: formEnabled,
          hidden: formHidden,
          allowed_user_ids: formAllowedUserIds
        });
        toast.success(i18n.t('libraries.toastCreated', { name: cleanName }));
      }
      modalOpen = false;
      await loadAll(true);
    } catch (err) {
      formError = err instanceof Error ? err.message : i18n.t('libraries.errSave');
    } finally {
      savingForm = false;
    }
  }

  async function toggleEnabled(vl: VirtualLibraryOverview) {
    try {
      await api.updateVirtualLibrary(vl.id, { enabled: !vl.enabled });
      toast.success(i18n.t('libraries.toastUpdated', { name: vl.name }));
      await loadAll(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('libraries.errSave'));
    }
  }

  async function toggleHidden(vl: VirtualLibraryOverview) {
    try {
      await api.updateVirtualLibrary(vl.id, { hidden: !vl.hidden });
      toast.success(i18n.t('libraries.toastUpdated', { name: vl.name }));
      await loadAll(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('libraries.errSave'));
    }
  }

  async function handleDelete(vl: VirtualLibraryOverview) {
    try {
      await api.deleteVirtualLibrary(vl.id);
      confirmDeleteId = null;
      toast.success(i18n.t('libraries.toastDeleted', { name: vl.name }));
      await loadAll(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('libraries.errDelete'));
    }
  }

  async function persistOrder(reordered: VirtualLibraryOverview[]) {
    overview = { ...overview, virtual_libraries: reordered };
    reordering = true;
    try {
      await api.reorderVirtualLibraries(reordered.map((v) => v.id));
      toast.success(i18n.t('libraries.toastReordered'));
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('libraries.errReorder'));
      await loadAll(true);
    } finally {
      reordering = false;
    }
  }

  function moveLibrary(index: number, delta: -1 | 1) {
    const nextIdx = index + delta;
    if (nextIdx < 0 || nextIdx >= overview.virtual_libraries.length) return;
    const copy = [...overview.virtual_libraries];
    const [moved] = copy.splice(index, 1);
    copy.splice(nextIdx, 0, moved);
    void persistOrder(copy);
  }

  function onDragStart(id: string) {
    draggingId = id;
  }

  function onDragOver(e: DragEvent, targetId: string) {
    e.preventDefault();
    if (draggingId && draggingId !== targetId) {
      dragOverId = targetId;
    }
  }

  function onDrop(e: DragEvent, targetId: string) {
    e.preventDefault();
    const srcId = draggingId;
    draggingId = null;
    dragOverId = null;
    if (!srcId || srcId === targetId) return;

    const copy = [...overview.virtual_libraries];
    const fromIdx = copy.findIndex((v) => v.id === srcId);
    const toIdx = copy.findIndex((v) => v.id === targetId);
    if (fromIdx < 0 || toIdx < 0) return;

    const [moved] = copy.splice(fromIdx, 1);
    copy.splice(toIdx, 0, moved);
    void persistOrder(copy);
  }

  function onDragEnd() {
    draggingId = null;
    dragOverId = null;
  }

  async function applyMappings(items: LibraryMappingItemPayload[]) {
    if (items.length === 0) return;
    savingMappings = true;
    try {
      const res = await api.updateLibraryMappings(items);
      toast.success(i18n.t('libraries.toastMappingsUpdated', { count: res.updated }));
      selectedUnmappedKeys = [];
      await loadAll(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('libraries.errMappings'));
    } finally {
      savingMappings = false;
    }
  }

  function toggleUnmappedSelection(key: string) {
    if (selectedUnmappedKeys.includes(key)) {
      selectedUnmappedKeys = selectedUnmappedKeys.filter((k) => k !== key);
    } else {
      selectedUnmappedKeys = [...selectedUnmappedKeys, key];
    }
  }

  function toggleSelectAllUnmapped() {
    if (selectedUnmappedKeys.length === overview.unmapped_libraries.length) {
      selectedUnmappedKeys = [];
    } else {
      selectedUnmappedKeys = overview.unmapped_libraries.map(unmappedKey);
    }
  }

  function handleBatchMap() {
    if (!batchTargetVLibId || selectedUnmappedKeys.length === 0) return;
    const selectedSet = new Set(selectedUnmappedKeys);
    const items: LibraryMappingItemPayload[] = overview.unmapped_libraries
      .filter((u) => selectedSet.has(unmappedKey(u)))
      .map((u) => ({
        upstream_id: u.upstream_id,
        upstream_library_id: u.upstream_library_id,
        status: 'mapped',
        virtual_library_id: batchTargetVLibId
      }));
    void applyMappings(items);
  }

  function handleBatchIgnore() {
    if (selectedUnmappedKeys.length === 0) return;
    const selectedSet = new Set(selectedUnmappedKeys);
    const items: LibraryMappingItemPayload[] = overview.unmapped_libraries
      .filter((u) => selectedSet.has(unmappedKey(u)))
      .map((u) => ({
        upstream_id: u.upstream_id,
        upstream_library_id: u.upstream_library_id,
        status: 'ignored'
      }));
    void applyMappings(items);
  }

  async function handleDiscoverAll() {
    discoveringAll = true;
    try {
      const res = await api.discoverAllLibraries();
      const results = res.results ?? [];
      const discovered = results.reduce((s, r) => s + (r.discovered || 0), 0);
      const auto = results.reduce((s, r) => s + (r.auto_mapped || 0), 0);
      toast.success(
        i18n.t('libraries.toastDiscoveredAll', {
          servers: results.length,
          discovered,
          auto
        })
      );
      await loadAll(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('libraries.errDiscover'));
    } finally {
      discoveringAll = false;
    }
  }

  async function handleSyncAll() {
    syncingAll = true;
    try {
      const res = await api.syncAllLibraries('full');
      if (res.queued > 0) {
        toast.success(i18n.t('libraries.toastSyncQueued', { count: res.queued }));
      } else {
        toast.info(i18n.t('libraries.toastSyncNone'));
      }
      await loadAll(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('libraries.errSync'));
    } finally {
      syncingAll = false;
    }
  }

  async function handleSyncOne(vl: VirtualLibraryOverview, mode: 'full' | 'incremental') {
    syncingId = vl.id;
    try {
      const res = await api.syncVirtualLibrary(vl.id, mode);
      if (res.queued > 0) {
        toast.success(i18n.t('libraries.toastSyncQueued', { count: res.queued }));
      } else {
        toast.info(i18n.t('libraries.toastSyncNone'));
      }
      await loadAll(true);
    } catch (err) {
      toast.error(err instanceof Error ? err.message : i18n.t('libraries.errSync'));
    } finally {
      syncingId = null;
    }
  }
</script>

<div class="space-y-6">
  <!-- Header -->
  <div class="flex flex-col gap-3 sm:flex-row sm:items-end sm:justify-between">
    <div class="min-w-0">
      <h2 class="text-lg font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
        {i18n.t('libraries.title')}
      </h2>
      <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
        {i18n.t('libraries.subtitle')}
      </p>
    </div>

    <div class="flex flex-wrap items-center gap-2">
      <button
        type="button"
        class="btn-secondary"
        disabled={discoveringAll}
        onclick={handleDiscoverAll}
      >
        {#if discoveringAll}
          <Loader2 class="h-3.5 w-3.5 animate-spin" />
          <span>{i18n.t('libraries.discoveringAll')}</span>
        {:else}
          <Radar class="h-3.5 w-3.5" />
          <span>{i18n.t('libraries.discoverAll')}</span>
        {/if}
      </button>

      <button type="button" class="btn-secondary" disabled={syncingAll} onclick={handleSyncAll}>
        {#if syncingAll}
          <Loader2 class="h-3.5 w-3.5 animate-spin" />
          <span>{i18n.t('libraries.syncingAll')}</span>
        {:else}
          <RefreshCw class="h-3.5 w-3.5" />
          <span>{i18n.t('libraries.syncAll')}</span>
        {/if}
      </button>

      <button type="button" class="btn-primary" onclick={openCreateModal}>
        <Plus class="h-3.5 w-3.5" />
        <span>{i18n.t('libraries.createBtn')}</span>
      </button>

      <button
        type="button"
        class="btn-ghost p-2"
        title={i18n.t('common.refresh')}
        aria-label={i18n.t('common.refresh')}
        disabled={refreshing || mediaLoading}
        onclick={() => {
          if (activeTab === 'aggregated') {
            void loadAggregatedMedia();
          } else {
            void loadAll();
          }
        }}
      >
        <RefreshCw class="h-4 w-4 {refreshing || mediaLoading ? 'animate-spin' : ''}" />
      </button>
    </div>
  </div>

  <!-- Segmented View Switcher: Virtual Libraries vs Deduplicated Multi-Source Media -->
  <div class="flex flex-wrap items-center justify-between gap-3">
    <div
      class="inline-flex rounded-xl border border-zinc-200/80 bg-white/75 p-1 backdrop-blur-md dark:border-white/[0.08] dark:bg-white/[0.04]"
      role="tablist"
    >
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'virtual'}
        onclick={() => switchTab('virtual')}
        class="inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium transition-all {activeTab ===
        'virtual'
          ? 'bg-zinc-950 text-zinc-50 shadow-xs dark:bg-zinc-100 dark:text-zinc-950'
          : 'text-zinc-600 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-100'}"
      >
        <Layers class="h-3.5 w-3.5" />
        <span>{i18n.t('libraries.tabVirtual')}</span>
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={activeTab === 'aggregated'}
        onclick={() => switchTab('aggregated')}
        class="inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-medium transition-all {activeTab ===
        'aggregated'
          ? 'bg-zinc-950 text-zinc-50 shadow-xs dark:bg-zinc-100 dark:text-zinc-950'
          : 'text-zinc-600 hover:text-zinc-950 dark:text-zinc-400 dark:hover:text-zinc-100'}"
      >
        <Film class="h-3.5 w-3.5" />
        <span>{i18n.t('libraries.tabAggregated')}</span>
        {#if mediaMultiTotal > 0}
          <span
            class="tnum rounded-full px-1.5 py-0.25 text-[10px] font-semibold {activeTab ===
            'aggregated'
              ? 'bg-emerald-500/20 text-emerald-300 dark:bg-emerald-600/20 dark:text-emerald-700'
              : 'bg-emerald-500/12 text-emerald-700 dark:bg-emerald-500/15 dark:text-emerald-300'}"
          >
            {mediaMultiTotal}
          </span>
        {/if}
      </button>
    </div>
  </div>

  {#if activeTab === 'aggregated'}
    <!-- Deduplicated Media & Aggregated Playback Sources Explorer -->
    <section class="space-y-4">
      <div class="surface-card space-y-3 p-3.5 sm:p-4">
        <div class="flex flex-col gap-2.5 lg:flex-row lg:items-center">
          <div class="relative min-w-0 flex-1">
            <Search
              class="pointer-events-none absolute top-1/2 left-3 h-3.5 w-3.5 -translate-y-1/2 text-zinc-400"
            />
            <input
              type="search"
              class="input-field pl-8"
              bind:value={mediaSearch}
              oninput={handleMediaSearchInput}
              onkeydown={(e) => {
                if (e.key === 'Enter') {
                  if (mediaSearchTimer) clearTimeout(mediaSearchTimer);
                  void loadAggregatedMedia(true);
                }
              }}
              placeholder={i18n.t('libraries.mediaSearchPlaceholder')}
            />
          </div>

          <div class="flex flex-wrap items-center gap-2">
            <select
              class="input-field w-auto min-w-[140px] py-1.5 text-xs"
              bind:value={mediaVLibFilter}
              onchange={() => void loadAggregatedMedia(true)}
            >
              <option value="">{i18n.t('libraries.mediaFilterAllLibs')}</option>
              {#each overview.virtual_libraries as vl (vl.id)}
                <option value={vl.id}>{vl.name}</option>
              {/each}
            </select>

            <select
              class="input-field w-auto min-w-[108px] py-1.5 text-xs"
              bind:value={mediaTypeFilter}
              onchange={() => void loadAggregatedMedia(true)}
            >
              <option value="">{i18n.t('libraries.mediaFilterAllTypes')}</option>
              <option value="movie">{i18n.t('libraries.mediaTypeMovie')}</option>
              <option value="series">{i18n.t('libraries.mediaTypeSeries')}</option>
            </select>

            <label
              class="inline-flex cursor-pointer items-center gap-1.5 rounded-xl border border-zinc-200/80 bg-zinc-50/80 px-2.5 py-1.5 text-xs text-zinc-700 select-none dark:border-white/[0.08] dark:bg-white/[0.04] dark:text-zinc-300"
            >
              <input
                type="checkbox"
                class="rounded border-zinc-300"
                bind:checked={mediaMultiOnly}
                onchange={() => void loadAggregatedMedia(true)}
              />
              <span>{i18n.t('libraries.mediaMultiOnly')}</span>
            </label>

            <button
              type="button"
              class="btn-secondary py-1.5 text-xs"
              disabled={probingVisible || mediaLoading || mediaItems.length === 0}
              onclick={handleProbeVisibleMedia}
            >
              {#if probingVisible}
                <Loader2 class="h-3.5 w-3.5 animate-spin" />
                <span>
                  {i18n.t('libraries.mediaProbingVisible', {
                    done: probingVisibleDone,
                    total: probingVisibleTotal
                  })}
                </span>
              {:else}
                <Radar class="h-3.5 w-3.5" />
                <span>{i18n.t('libraries.mediaProbeVisible')}</span>
              {/if}
            </button>
          </div>
        </div>

        <p class="text-[11px] text-zinc-500 dark:text-zinc-400">
          {i18n.t('libraries.mediaQuotaHint')}
        </p>
      </div>

      {#if mediaLoading && !mediaLoadedOnce}
        <div class="surface-card">
          <StatePanel
            state="loading"
            title={i18n.t('libraries.mediaLoadingTitle')}
            description={i18n.t('libraries.mediaLoadingDesc')}
          />
        </div>
      {:else if mediaError}
        <div class="surface-card">
          <StatePanel
            state="error"
            title={i18n.t('libraries.errorTitle')}
            description={mediaError}
            onRetry={() => void loadAggregatedMedia()}
          />
        </div>
      {:else if mediaItems.length === 0}
        <div class="surface-card">
          <StatePanel
            state="empty"
            title={i18n.t('libraries.mediaEmptyTitle')}
            description={i18n.t('libraries.mediaEmptyDesc')}
          />
        </div>
      {:else}
        <div class="grid grid-cols-1 gap-4 xl:grid-cols-2">
          {#each mediaItems as item (item.id)}
            <AggregatedMediaCard
              {item}
              probing={probingMediaIds.includes(item.id)}
              onProbe={handleProbeMediaItem}
            />
          {/each}
        </div>

        <!-- Pagination Footer -->
        <div
          class="flex flex-col items-center justify-between gap-2 pt-1 text-xs text-zinc-500 sm:flex-row dark:text-zinc-400"
        >
          <p class="tnum">
            {i18n.t('libraries.mediaShowing', {
              start: mediaOffset + 1,
              end: Math.min(mediaOffset + mediaItems.length, mediaTotal),
              total: mediaTotal,
              multi: mediaMultiTotal
            })}
          </p>

          {#if mediaTotal > MEDIA_PAGE_SIZE}
            <div class="flex items-center gap-2">
              <button
                type="button"
                class="btn-secondary py-1 text-xs"
                disabled={mediaLoading || mediaOffset === 0}
                onclick={() => {
                  mediaOffset = Math.max(0, mediaOffset - MEDIA_PAGE_SIZE);
                  void loadAggregatedMedia();
                }}
              >
                {i18n.t('libraries.mediaPrevPage')}
              </button>
              <button
                type="button"
                class="btn-secondary py-1 text-xs"
                disabled={mediaLoading || mediaOffset + MEDIA_PAGE_SIZE >= mediaTotal}
                onclick={() => {
                  mediaOffset = mediaOffset + MEDIA_PAGE_SIZE;
                  void loadAggregatedMedia();
                }}
              >
                {i18n.t('libraries.mediaNextPage')}
              </button>
            </div>
          {/if}
        </div>
      {/if}
    </section>
  {:else if loading}
    <div class="surface-card">
      <StatePanel
        state="loading"
        title={i18n.t('libraries.loadingTitle')}
        description={i18n.t('libraries.loadingDesc')}
      />
    </div>
  {:else if error}
    <div class="surface-card">
      <StatePanel
        state="error"
        title={i18n.t('libraries.errorTitle')}
        description={error}
        onRetry={() => loadAll()}
      />
    </div>
  {:else}
    <!-- Honest Live Metrics Strip -->
    <div class="grid grid-cols-2 gap-3 lg:grid-cols-4">
      <div class="surface-card px-4 py-3.5">
        <p class="text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
          {i18n.t('libraries.summaryVirtual')}
        </p>
        <p class="tnum mt-1 text-2xl font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
          {summary.enabledVirtual}
        </p>
        <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
          {i18n.t('libraries.summaryHint', {
            enabled: summary.enabledVirtual,
            total: summary.totalVirtual
          })}
        </p>
      </div>

      <div class="surface-card px-4 py-3.5">
        <p class="text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
          {i18n.t('libraries.summaryMapped')}
        </p>
        <p class="tnum mt-1 text-2xl font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
          {summary.mappedUpstream}
        </p>
        <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
          {i18n.t('libraries.sectionIgnored', { count: overview.ignored_libraries.length })}
        </p>
      </div>

      <div class="surface-card px-4 py-3.5">
        <p class="text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
          {i18n.t('libraries.summaryUnmapped')}
        </p>
        <p
          class="tnum mt-1 text-2xl font-semibold tracking-tight {summary.unmappedCount > 0
            ? 'text-amber-600 dark:text-amber-400'
            : 'text-zinc-950 dark:text-zinc-50'}"
        >
          {summary.unmappedCount}
        </p>
        <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
          {summary.unmappedCount > 0
            ? i18n.t('status.unmapped')
            : i18n.t('status.mapped')}
        </p>
      </div>

      <div class="surface-card px-4 py-3.5">
        <p class="text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
          {i18n.t('libraries.summaryDeduped')}
        </p>
        <p class="tnum mt-1 text-2xl font-semibold tracking-tight text-zinc-950 dark:text-zinc-50">
          {summary.dedupedItems.toLocaleString()}
        </p>
        <p class="tnum mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
          {i18n.t('libraries.summaryIndexedHint', {
            count: summary.totalMappedItems.toLocaleString()
          })}
        </p>
      </div>
    </div>

    <!-- Unmapped Upstream Libraries Section (top priority when pending items exist) -->
    {#if overview.unmapped_libraries.length > 0}
      <section class="surface-card overflow-hidden border-amber-500/25">
        <div
          class="flex flex-col gap-3 border-b border-zinc-200/70 bg-amber-500/[0.04] px-4 py-3.5 sm:flex-row sm:items-center sm:justify-between dark:border-white/[0.08]"
        >
          <div class="min-w-0">
            <div class="flex items-center gap-2">
              <h3 class="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
                {i18n.t('libraries.sectionUnmapped', { count: overview.unmapped_libraries.length })}
              </h3>
              <StatusBadge status="unmapped" />
            </div>
            <p class="mt-0.5 text-xs text-zinc-500 dark:text-zinc-400">
              {i18n.t('libraries.unmappedDesc')}
            </p>
          </div>

          <div class="flex flex-wrap items-center gap-2">
            <button
              type="button"
              class="btn-ghost text-xs"
              onclick={toggleSelectAllUnmapped}
            >
              <CheckSquare class="h-3.5 w-3.5" />
              <span>{i18n.t('libraries.selectAll')}</span>
            </button>

            {#if selectedUnmappedKeys.length > 0}
              <span class="text-xs font-medium text-zinc-600 dark:text-zinc-300">
                {i18n.t('libraries.selectedCount', { count: selectedUnmappedKeys.length })}
              </span>
              <select
                class="input-field w-44 py-1 text-xs"
                bind:value={batchTargetVLibId}
              >
                <option value="">{i18n.t('libraries.batchTargetPlaceholder')}</option>
                {#each overview.virtual_libraries as vl (vl.id)}
                  <option value={vl.id}>{vl.name}</option>
                {/each}
              </select>
              <button
                type="button"
                class="btn-primary py-1 text-xs"
                disabled={!batchTargetVLibId || savingMappings}
                onclick={handleBatchMap}
              >
                {i18n.t('libraries.batchMap')}
              </button>
              <button
                type="button"
                class="btn-secondary py-1 text-xs"
                disabled={savingMappings}
                onclick={handleBatchIgnore}
              >
                {i18n.t('libraries.batchIgnore')}
              </button>
            {/if}
          </div>
        </div>

        <div class="divide-y divide-zinc-200/70 dark:divide-white/[0.06]">
          {#each overview.unmapped_libraries as item (unmappedKey(item))}
            {@const key = unmappedKey(item)}
            {@const checked = selectedUnmappedKeys.includes(key)}
            <div class="flex flex-col gap-3 px-4 py-3 sm:flex-row sm:items-center sm:justify-between">
              <div class="flex min-w-0 items-start gap-3">
                <input
                  type="checkbox"
                  class="mt-1 rounded border-zinc-300 dark:border-zinc-700"
                  checked={checked}
                  onchange={() => toggleUnmappedSelection(key)}
                />
                <div class="min-w-0">
                  <div class="flex flex-wrap items-center gap-2">
                    <span
                      class="rounded-md bg-zinc-950/[0.06] px-1.5 py-0.5 text-[11px] font-medium text-zinc-700 dark:bg-white/[0.08] dark:text-zinc-300"
                    >
                      {item.upstream_name}
                    </span>
                    <span class="truncate text-sm font-medium text-zinc-950 dark:text-zinc-50">
                      {item.name}
                    </span>
                    {#if item.collection_type}
                      <span class="font-mono text-[11px] text-zinc-500 dark:text-zinc-400">
                        {item.collection_type}
                      </span>
                    {/if}
                    {#if item.item_count_reported > 0}
                      <span class="tnum text-[11px] text-zinc-500 dark:text-zinc-400">
                        {i18n.t('drawer.libraryReportedCount', { count: item.item_count_reported })}
                      </span>
                    {/if}
                  </div>
                  {#if item.suggested_virtual_library_id && item.suggested_virtual_library_name}
                    <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
                      {i18n.t('drawer.librarySuggested', {
                        name: item.suggested_virtual_library_name,
                        pct: Math.round((item.suggestion_confidence || 0) * 100)
                      })}
                    </p>
                  {/if}
                </div>
              </div>

              <div class="flex flex-wrap items-center gap-2 pl-6 sm:pl-0">
                {#if item.suggested_virtual_library_id && item.suggested_virtual_library_name}
                  <button
                    type="button"
                    class="btn-secondary py-1 text-xs"
                    disabled={savingMappings}
                    onclick={() =>
                      applyMappings([
                        {
                          upstream_id: item.upstream_id,
                          upstream_library_id: item.upstream_library_id,
                          status: 'mapped',
                          virtual_library_id: item.suggested_virtual_library_id
                        }
                      ])}
                  >
                    {i18n.t('libraries.acceptSuggestion', {
                      name: item.suggested_virtual_library_name
                    })}
                  </button>
                {/if}

                <select
                  aria-label={i18n.t('drawer.libraryMappingSelect')}
                  class="input-field w-40 py-1 text-xs"
                  disabled={savingMappings}
                  value=""
                  onchange={(e) => {
                    const target = (e.currentTarget as HTMLSelectElement).value;
                    if (target) {
                      void applyMappings([
                        {
                          upstream_id: item.upstream_id,
                          upstream_library_id: item.upstream_library_id,
                          status: 'mapped',
                          virtual_library_id: target
                        }
                      ]);
                    }
                  }}
                >
                  <option value="">{i18n.t('libraries.assignTo')}</option>
                  {#each overview.virtual_libraries as vl (vl.id)}
                    <option value={vl.id}>{vl.name}</option>
                  {/each}
                </select>

                <button
                  type="button"
                  class="btn-ghost py-1 text-xs text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100"
                  disabled={savingMappings}
                  onclick={() =>
                    applyMappings([
                      {
                        upstream_id: item.upstream_id,
                        upstream_library_id: item.upstream_library_id,
                        status: 'ignored'
                      }
                    ])}
                >
                  {i18n.t('libraries.ignoreBtn')}
                </button>
              </div>
            </div>
          {/each}
        </div>
      </section>
    {/if}

    <!-- Virtual Libraries List (Drag-and-Drop Reorderable) -->
    <section class="space-y-3">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <div>
          <h3 class="text-sm font-semibold text-zinc-950 dark:text-zinc-50">
            {i18n.t('libraries.sectionVirtual', { count: overview.virtual_libraries.length })}
          </h3>
          <p class="text-xs text-zinc-500 dark:text-zinc-400">
            {i18n.t('libraries.dragHint')}
          </p>
        </div>
      </div>

      {#if overview.virtual_libraries.length === 0}
        <div class="surface-card">
          <StatePanel
            state="empty"
            title={i18n.t('libraries.emptyTitle')}
            description={i18n.t('libraries.emptyDesc')}
          >
            {#snippet action()}
              <button type="button" class="btn-primary" onclick={openCreateModal}>
                <Plus class="h-3.5 w-3.5" />
                <span>{i18n.t('libraries.createBtn')}</span>
              </button>
            {/snippet}
          </StatePanel>
        </div>
      {:else}
        <div class="space-y-3">
          {#each overview.virtual_libraries as vl, idx (vl.id)}
            {@const IconComp = resolveIcon(vl.icon)}
            {@const isDragging = draggingId === vl.id}
            {@const isDropTarget = dragOverId === vl.id}
            <div
              draggable="true"
              ondragstart={() => onDragStart(vl.id)}
              ondragover={(e) => onDragOver(e, vl.id)}
              ondrop={(e) => onDrop(e, vl.id)}
              ondragend={onDragEnd}
              role="listitem"
              class="surface-card p-4 transition-all {isDragging
                ? 'opacity-50'
                : ''} {isDropTarget
                ? 'ring-2 ring-zinc-900/40 dark:ring-zinc-100/40'
                : ''} {!vl.enabled ? 'opacity-70' : ''}"
            >
              <div class="flex flex-col gap-4 lg:flex-row lg:items-start lg:justify-between">
                <!-- Left: Drag Handle + Icon + Identity + Mappings -->
                <div class="flex min-w-0 flex-1 items-start gap-3">
                  <div class="flex flex-col items-center gap-1 pt-0.5 text-zinc-400">
                    <span
                      class="cursor-grab text-zinc-400 hover:text-zinc-700 active:cursor-grabbing dark:hover:text-zinc-200"
                      title={i18n.t('libraries.dragHint')}
                    >
                      <GripVertical class="h-4 w-4" />
                    </span>
                    <button
                      type="button"
                      class="rounded p-0.5 hover:bg-zinc-950/[0.06] disabled:opacity-30 dark:hover:bg-white/[0.08]"
                      title={i18n.t('libraries.moveUp')}
                      aria-label={i18n.t('libraries.moveUp')}
                      disabled={idx === 0 || reordering}
                      onclick={() => moveLibrary(idx, -1)}
                    >
                      <ArrowUp class="h-3 w-3" />
                    </button>
                    <button
                      type="button"
                      class="rounded p-0.5 hover:bg-zinc-950/[0.06] disabled:opacity-30 dark:hover:bg-white/[0.08]"
                      title={i18n.t('libraries.moveDown')}
                      aria-label={i18n.t('libraries.moveDown')}
                      disabled={idx === overview.virtual_libraries.length - 1 || reordering}
                      onclick={() => moveLibrary(idx, 1)}
                    >
                      <ArrowDown class="h-3 w-3" />
                    </button>
                  </div>

                  <div
                    class="flex h-10 w-10 shrink-0 items-center justify-center rounded-xl border border-zinc-200/80 bg-zinc-100/80 text-zinc-800 dark:border-white/[0.08] dark:bg-white/[0.05] dark:text-zinc-100"
                  >
                    <IconComp class="h-5 w-5" strokeWidth={1.75} />
                  </div>

                  <div class="min-w-0 flex-1">
                    <div class="flex flex-wrap items-center gap-2">
                      <h4 class="truncate text-sm font-semibold text-zinc-950 dark:text-zinc-50">
                        {vl.name}
                      </h4>
                      <span
                        class="rounded-md bg-zinc-100 px-1.5 py-0.5 text-[11px] font-medium text-zinc-600 dark:bg-zinc-800 dark:text-zinc-300"
                      >
                        {categoryLabel(vl.media_category)}
                      </span>
                      <span class="font-mono text-[11px] text-zinc-400 dark:text-zinc-500">
                        {vl.collection_type}
                      </span>
                      <StatusBadge status={vl.enabled ? 'enabled' : 'disabled'} />
                      {#if vl.hidden}
                        <StatusBadge status="hidden" />
                      {/if}
                      <StatusBadge status={vl.index_status} />
                    </div>

                    <!-- Real counts & access metadata -->
                    <div
                      class="tnum mt-2 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-zinc-500 dark:text-zinc-400"
                    >
                      <span>
                        {i18n.t('libraries.aggregatedCount')}:
                        <strong class="font-medium text-zinc-900 dark:text-zinc-100">
                          {vl.index_status === 'not_indexed' && vl.total_mapped_items === 0
                            ? i18n.t('libraries.notIndexedCount')
                            : vl.total_mapped_items.toLocaleString()}
                        </strong>
                      </span>
                      <span>
                        {i18n.t('libraries.dedupedCount')}:
                        <strong class="font-medium text-zinc-900 dark:text-zinc-100">
                          {vl.index_status === 'not_indexed' && vl.deduped_items === 0
                            ? i18n.t('libraries.notIndexedCount')
                            : vl.deduped_items.toLocaleString()}
                        </strong>
                      </span>
                      <span class="inline-flex items-center gap-1">
                        <Users class="h-3 w-3" />
                        {vl.allowed_user_ids?.length > 0
                          ? i18n.t('libraries.selectedUsers', { count: vl.allowed_user_ids.length })
                          : i18n.t('libraries.allUsers')}
                      </span>
                      <span>
                        {vl.last_synced_at
                          ? i18n.t('libraries.lastUpdated', {
                              time: formatRelativeTime(vl.last_synced_at)
                            })
                          : i18n.t('libraries.neverSynced')}
                      </span>
                    </div>

                    {#if vl.index_status === 'syncing' || vl.index_status === 'partial'}
                      <div class="mt-2.5 max-w-sm">
                        <div class="flex items-center justify-between text-[11px] text-zinc-500 dark:text-zinc-400">
                          <span>{i18n.t('libraries.indexStatusLabel')}</span>
                          <span class="tnum font-mono">{Math.round(vl.sync_progress || 0)}%</span>
                        </div>
                        <div class="mt-1 h-1.5 w-full overflow-hidden rounded-full bg-zinc-200/80 dark:bg-zinc-800">
                          <div
                            class="h-full rounded-full transition-all {vl.index_status === 'syncing'
                              ? 'bg-sky-500'
                              : 'bg-amber-500'}"
                            style="width: {Math.max(4, Math.min(100, Math.round(vl.sync_progress || 0)))}%"
                          ></div>
                        </div>
                      </div>
                    {/if}

                    <!-- Mapped upstream libraries chips -->
                    <div class="mt-3">
                      {#if vl.mappings.length === 0}
                        <p class="text-[11px] text-zinc-400 dark:text-zinc-500">
                          {i18n.t('libraries.noMappedSources')}
                        </p>
                      {:else}
                        <div class="flex flex-wrap items-center gap-1.5">
                          {#each vl.mappings as m (`${m.upstream_id}:${m.upstream_library_id}`)}
                            <span
                              class="inline-flex items-center gap-1.5 rounded-lg border border-zinc-200/80 bg-zinc-50/90 px-2 py-1 text-[11px] text-zinc-700 dark:border-white/[0.08] dark:bg-white/[0.04] dark:text-zinc-300"
                            >
                              <span class="font-medium text-zinc-900 dark:text-zinc-100">
                                {m.upstream_name}
                              </span>
                              <span class="text-zinc-400">/</span>
                              <span>{m.name}</span>
                              <span class="text-[10px] text-zinc-400">
                                ({m.mapping_source === 'auto'
                                  ? i18n.t('libraries.sourceAuto')
                                  : i18n.t('libraries.sourceManual')})
                              </span>
                              {#if m.sync_state?.status === 'syncing'}
                                <Loader2 class="h-3 w-3 animate-spin text-sky-500" />
                              {:else if m.sync_state?.status === 'completed'}
                                <span class="h-1.5 w-1.5 rounded-full bg-emerald-500"></span>
                              {:else if m.sync_state?.status === 'failed'}
                                <span
                                  class="h-1.5 w-1.5 rounded-full bg-rose-500"
                                  title={m.sync_state.last_error}
                                ></span>
                              {/if}
                              <button
                                type="button"
                                class="ml-0.5 rounded p-0.5 text-zinc-400 hover:bg-zinc-200/70 hover:text-zinc-900 dark:hover:bg-white/10 dark:hover:text-zinc-100"
                                title={i18n.t('libraries.unmapSource')}
                                aria-label={i18n.t('libraries.unmapSource')}
                                disabled={savingMappings}
                                onclick={() =>
                                  applyMappings([
                                    {
                                      upstream_id: m.upstream_id,
                                      upstream_library_id: m.upstream_library_id,
                                      status: 'unmapped'
                                    }
                                  ])}
                              >
                                <X class="h-3 w-3" />
                              </button>
                            </span>
                          {/each}
                        </div>
                      {/if}
                    </div>
                  </div>
                </div>

                <!-- Right: Quick Actions -->
                <div class="flex flex-wrap items-center gap-1.5 lg:shrink-0">
                  <button
                    type="button"
                    class="btn-secondary px-2.5 py-1.5 text-xs"
                    disabled={syncingId === vl.id || vl.mapped_count === 0}
                    onclick={() => handleSyncOne(vl, 'full')}
                  >
                    <RefreshCw
                      class="h-3.5 w-3.5 {syncingId === vl.id || vl.index_status === 'syncing'
                        ? 'animate-spin'
                        : ''}"
                    />
                    <span>{i18n.t('libraries.syncBtn')}</span>
                  </button>

                  {#if vl.index_status === 'indexed' || vl.index_status === 'partial'}
                    <button
                      type="button"
                      class="btn-ghost px-2 py-1.5 text-xs"
                      disabled={syncingId === vl.id}
                      onclick={() => handleSyncOne(vl, 'incremental')}
                    >
                      {i18n.t('libraries.syncIncremental')}
                    </button>
                  {/if}

                  <button
                    type="button"
                    class="btn-ghost p-1.5"
                    title={vl.enabled ? i18n.t('libraries.toggleDisable') : i18n.t('libraries.toggleEnable')}
                    aria-label={vl.enabled ? i18n.t('libraries.toggleDisable') : i18n.t('libraries.toggleEnable')}
                    onclick={() => toggleEnabled(vl)}
                  >
                    <Power class="h-3.5 w-3.5 {vl.enabled ? 'text-emerald-600 dark:text-emerald-400' : 'text-zinc-400'}" />
                  </button>

                  <button
                    type="button"
                    class="btn-ghost p-1.5"
                    title={vl.hidden ? i18n.t('libraries.toggleShow') : i18n.t('libraries.toggleHide')}
                    aria-label={vl.hidden ? i18n.t('libraries.toggleShow') : i18n.t('libraries.toggleHide')}
                    onclick={() => toggleHidden(vl)}
                  >
                    {#if vl.hidden}
                      <EyeOff class="h-3.5 w-3.5 text-amber-600 dark:text-amber-400" />
                    {:else}
                      <Eye class="h-3.5 w-3.5" />
                    {/if}
                  </button>

                  <button
                    type="button"
                    class="btn-ghost p-1.5"
                    title={i18n.t('common.edit')}
                    aria-label={i18n.t('common.edit')}
                    onclick={() => openEditModal(vl)}
                  >
                    <Pencil class="h-3.5 w-3.5" />
                  </button>

                  {#if confirmDeleteId === vl.id}
                    <div class="flex items-center gap-1.5 rounded-lg border border-rose-500/25 bg-rose-500/8 px-2 py-1 text-xs">
                      <button
                        type="button"
                        class="font-medium text-rose-700 hover:underline dark:text-rose-300"
                        onclick={() => handleDelete(vl)}
                      >
                        {i18n.t('common.confirmDelete')}
                      </button>
                      <button
                        type="button"
                        class="text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100"
                        onclick={() => (confirmDeleteId = null)}
                      >
                        {i18n.t('common.cancel')}
                      </button>
                    </div>
                  {:else}
                    <button
                      type="button"
                      class="btn-ghost p-1.5 text-zinc-400 hover:text-rose-600 dark:hover:text-rose-400"
                      title={i18n.t('common.delete')}
                      aria-label={i18n.t('common.delete')}
                      onclick={() => (confirmDeleteId = vl.id)}
                    >
                      <Trash2 class="h-3.5 w-3.5" />
                    </button>
                  {/if}
                </div>
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </section>

    <!-- Collapsible Ignored Libraries Section -->
    {#if overview.ignored_libraries.length > 0}
      <section class="surface-card overflow-hidden">
        <button
          type="button"
          class="flex w-full items-center justify-between px-4 py-3 text-left text-xs font-semibold text-zinc-700 transition-colors hover:bg-zinc-950/[0.02] dark:text-zinc-300 dark:hover:bg-white/[0.02]"
          onclick={() => (showIgnored = !showIgnored)}
        >
          <span class="flex items-center gap-2">
            {#if showIgnored}
              <ChevronDown class="h-4 w-4 text-zinc-400" />
            {:else}
              <ChevronRight class="h-4 w-4 text-zinc-400" />
            {/if}
            <span>{i18n.t('libraries.sectionIgnored', { count: overview.ignored_libraries.length })}</span>
          </span>
          <StatusBadge status="ignored" />
        </button>

        {#if showIgnored}
          <div class="divide-y divide-zinc-200/70 border-t border-zinc-200/70 dark:divide-white/[0.06] dark:border-white/[0.08]">
            {#each overview.ignored_libraries as item (`${item.upstream_id}:${item.upstream_library_id}`)}
              <div class="flex flex-wrap items-center justify-between gap-2 px-4 py-2.5 text-xs">
                <div class="flex items-center gap-2">
                  <span class="rounded bg-zinc-100 px-1.5 py-0.5 text-[11px] text-zinc-600 dark:bg-zinc-800 dark:text-zinc-400">
                    {item.upstream_name}
                  </span>
                  <span class="font-medium text-zinc-800 dark:text-zinc-200">{item.name}</span>
                  {#if item.collection_type}
                    <span class="font-mono text-[11px] text-zinc-400">{item.collection_type}</span>
                  {/if}
                </div>
                <div class="flex items-center gap-2">
                  <select
                    aria-label={i18n.t('drawer.libraryMappingSelect')}
                    class="input-field w-36 py-1 text-xs"
                    disabled={savingMappings}
                    value=""
                    onchange={(e) => {
                      const target = (e.currentTarget as HTMLSelectElement).value;
                      if (target) {
                        void applyMappings([
                          {
                            upstream_id: item.upstream_id,
                            upstream_library_id: item.upstream_library_id,
                            status: 'mapped',
                            virtual_library_id: target
                          }
                        ]);
                      }
                    }}
                  >
                    <option value="">{i18n.t('libraries.assignTo')}</option>
                    {#each overview.virtual_libraries as vl (vl.id)}
                      <option value={vl.id}>{vl.name}</option>
                    {/each}
                  </select>
                  <button
                    type="button"
                    class="btn-ghost py-1 text-xs"
                    disabled={savingMappings}
                    onclick={() =>
                      applyMappings([
                        {
                          upstream_id: item.upstream_id,
                          upstream_library_id: item.upstream_library_id,
                          status: 'unmapped'
                        }
                      ])}
                  >
                    <RotateCcw class="h-3.5 w-3.5" />
                    <span>{i18n.t('libraries.restoreBtn')}</span>
                  </button>
                </div>
              </div>
            {/each}
          </div>
        {/if}
      </section>
    {/if}
  {/if}
</div>

<!-- Create / Edit Virtual Library Modal -->
<Modal
  open={modalOpen}
  title={editingLib ? i18n.t('libraries.modalEditTitle') : i18n.t('libraries.modalCreateTitle')}
  subtitle={i18n.t('libraries.modalSubtitle')}
  maxWidth="max-w-xl"
  onClose={() => (modalOpen = false)}
>
  <form id="vlib-form" onsubmit={handleSaveModal} class="space-y-4">
    {#if formError}
      <div class="rounded-xl border border-rose-500/25 bg-rose-500/8 px-3 py-2 text-xs text-rose-700 dark:text-rose-300">
        {formError}
      </div>
    {/if}

    <div>
      <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="vl-name">
        {i18n.t('libraries.fieldName')}
      </label>
      <input
        id="vl-name"
        class="input-field"
        bind:value={formName}
        placeholder={i18n.t('libraries.fieldNamePlaceholder')}
        maxlength="80"
        required
      />
    </div>

    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="vl-cat">
          {i18n.t('libraries.fieldCategory')}
        </label>
        <select
          id="vl-cat"
          class="input-field"
          value={formCategory}
          onchange={(e) => handleCategoryChange((e.currentTarget as HTMLSelectElement).value)}
        >
          {#each categoryOptions as opt (opt.value)}
            <option value={opt.value}>{i18n.t(opt.labelKey)}</option>
          {/each}
        </select>
      </div>

      <div>
        <label class="mb-1 block text-xs font-medium text-zinc-700 dark:text-zinc-300" for="vl-ct">
          {i18n.t('libraries.fieldCollectionType')}
        </label>
        <select id="vl-ct" class="input-field" bind:value={formCollectionType}>
          {#each collectionTypeOptions as opt (opt.value)}
            <option value={opt.value}>{i18n.t(opt.labelKey)}</option>
          {/each}
        </select>
      </div>
    </div>

    <div>
      <p class="mb-1.5 text-xs font-medium text-zinc-700 dark:text-zinc-300">
        {i18n.t('libraries.fieldIcon')}
      </p>
      <div class="grid grid-cols-5 gap-2 sm:grid-cols-10">
        {#each iconOptions as opt (opt.id)}
          {@const IconChoice = opt.icon}
          <button
            type="button"
            onclick={() => (formIcon = opt.id)}
            aria-label={opt.id}
            class="flex h-9 items-center justify-center rounded-xl border transition-all {formIcon === opt.id
              ? 'border-zinc-950 bg-zinc-950 text-zinc-50 dark:border-zinc-100 dark:bg-zinc-100 dark:text-zinc-950'
              : 'border-zinc-200/80 bg-white/60 text-zinc-600 hover:border-zinc-400 dark:border-white/[0.08] dark:bg-white/[0.03] dark:text-zinc-400 dark:hover:border-white/20'}"
          >
            <IconChoice class="h-4 w-4" />
          </button>
        {/each}
      </div>
    </div>

    <div class="space-y-2 rounded-xl border border-zinc-200/70 p-3 dark:border-white/[0.08]">
      <p class="text-xs font-medium text-zinc-700 dark:text-zinc-300">
        {i18n.t('libraries.fieldVisibility')}
      </p>
      <label class="flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300">
        <input type="checkbox" bind:checked={formEnabled} class="rounded border-zinc-300" />
        <span>{i18n.t('libraries.fieldEnabled')}</span>
      </label>
      <label class="flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300">
        <input type="checkbox" bind:checked={formHidden} class="rounded border-zinc-300" />
        <span>{i18n.t('libraries.fieldHidden')}</span>
      </label>
    </div>

    {#if users.length > 0}
      <div class="space-y-2 rounded-xl border border-zinc-200/70 p-3 dark:border-white/[0.08]">
        <p class="text-xs font-medium text-zinc-700 dark:text-zinc-300">
          {i18n.t('libraries.fieldAccess')}
        </p>
        <p class="text-[11px] text-zinc-500 dark:text-zinc-400">
          {i18n.t('libraries.fieldAccessHint')}
        </p>
        <div class="grid max-h-36 grid-cols-1 gap-1.5 overflow-y-auto pt-1 sm:grid-cols-2">
          {#each users as u (u.id)}
            <label class="flex items-center gap-2 rounded-lg px-2 py-1 text-xs text-zinc-700 hover:bg-zinc-950/[0.03] dark:text-zinc-300 dark:hover:bg-white/[0.04]">
              <input
                type="checkbox"
                checked={formAllowedUserIds.includes(u.id)}
                onchange={() => toggleAllowedUser(u.id)}
                class="rounded border-zinc-300"
              />
              <span class="truncate">{u.display_name || u.username}</span>
              <span class="text-[11px] text-zinc-400">@{u.username}</span>
            </label>
          {/each}
        </div>
      </div>
    {/if}
  </form>

  {#snippet footer()}
    <button type="button" class="btn-secondary" onclick={() => (modalOpen = false)}>
      {i18n.t('common.cancel')}
    </button>
    <button type="submit" form="vlib-form" class="btn-primary" disabled={savingForm}>
      {#if savingForm}
        <Loader2 class="h-3.5 w-3.5 animate-spin" />
      {/if}
      <span>{i18n.t('common.save')}</span>
    </button>
  {/snippet}
</Modal>
