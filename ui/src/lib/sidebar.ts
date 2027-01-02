const KEY = 'sartor-ui-sidebar-collapsed';

export function readSidebarCollapsed(): boolean {
  try {
    return localStorage.getItem(KEY) === '1';
  } catch {
    return false;
  }
}

export function writeSidebarCollapsed(collapsed: boolean) {
  try {
    localStorage.setItem(KEY, collapsed ? '1' : '0');
  } catch {
    // It then only lasts until the page is loaded again.
  }
  document.documentElement.dataset.sidebar = collapsed ? 'collapsed' : 'expanded';
}

/** Apply stored sidebar width before paint. */
export function initSidebarCollapsed() {
  const collapsed = readSidebarCollapsed();
  document.documentElement.dataset.sidebar = collapsed ? 'collapsed' : 'expanded';
}

export function sidebarToggleKey(e: KeyboardEvent) {
  return e.key === '[' && !e.metaKey && !e.ctrlKey && !e.altKey && !/INPUT|TEXTAREA|SELECT/.test((e.target as HTMLElement | null)?.tagName ?? '');
}