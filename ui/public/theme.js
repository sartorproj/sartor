// Sets the theme before the page is drawn, so that it doesn't flash. A file of its own, because a
// Content-Security-Policy can forbid scripts within the page. See src/components/ThemeProvider.tsx.
(function () {
  var theme;
  try {
    theme = localStorage.getItem('sartor-ui-theme');
  } catch (e) {
    // Storage can be blocked.
  }
  if (theme !== 'dark' && theme !== 'light') theme = matchMedia('(prefers-color-scheme: dark)').matches ? 'dark' : 'light';
  document.documentElement.classList.add(theme);
  try {
    document.documentElement.dataset.sidebar = localStorage.getItem('sartor-ui-sidebar-collapsed') === '1' ? 'collapsed' : 'expanded';
  } catch (e) {
    document.documentElement.dataset.sidebar = 'expanded';
  }
})();
