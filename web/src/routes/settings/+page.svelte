<script lang="ts">
	import TabNav from '#lib/components/TabNav.svelte';
	import CollectionMaintenance from '#lib/components/CollectionMaintenance.svelte';
	import TagStatisticsSettings from '#lib/components/TagStatisticsSettings.svelte';
	import HiddenFiltersSettings from '#lib/components/HiddenFiltersSettings.svelte';
</script>

<TabNav active="settings" />
<div class="space-y-6 p-4">
	<CollectionMaintenance />
	<TagStatisticsSettings />
	<HiddenFiltersSettings />
</div>
