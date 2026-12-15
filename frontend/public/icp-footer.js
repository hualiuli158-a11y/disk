(() => {
  const root = document.getElementById('root');
  const footer = document.getElementById('icp-footer');
  if (!root || !footer) return;

  const update = () => {
    if (!root.firstElementChild) return;
    const visible = Boolean(root.querySelector('.auth-page'));
    footer.hidden = !visible;
    document.body.classList.toggle('has-icp-footer', visible);
  };

  new MutationObserver(update).observe(root, { childList: true, subtree: true });
  update();
})();
