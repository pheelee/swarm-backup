try {
  const theme = localStorage.getItem('swarm-backup-theme');
  if (theme === 'light' || theme === 'dark') document.documentElement.dataset.theme = theme;
} catch (_) {
  // Use the system preference when browser storage is unavailable.
}
