'use strict';
// Copier : <button type="button" data-copy="#id">Copier</button>
document.addEventListener('click', async (e) => {
  const b = e.target.closest('[data-copy]');
  if (!b) return;
  const el = document.querySelector(b.dataset.copy);
  const old = b.textContent;
  try {
    await navigator.clipboard.writeText(el.textContent.trim());
    b.textContent = 'Copié';
  } catch {
    const s = getSelection();
    s.selectAllChildren(el);
    b.textContent = 'Sélectionné : copiez';
  }
  setTimeout(() => { b.textContent = old; }, 2000);
});
// Confirmation : <form data-confirm="Texte">
document.addEventListener('submit', (e) => {
  const t = e.target.dataset.confirm;
  if (t && !confirm(t)) { e.preventDefault(); return; }
  // Un seul envoi par clic ; le bouton revient si la page est restaurée.
  setTimeout(() => e.target.querySelectorAll('button').forEach((b) => { b.disabled = true; }), 0);
});
addEventListener('pageshow', (e) => { if (e.persisted) location.reload(); });
// Attente : <div data-poll="/adresse"> recharge la page quand la réponse JSON contient {"ready":true}.
for (const el of document.querySelectorAll('[data-poll]')) {
  const tick = async () => {
    try {
      const r = await fetch(el.dataset.poll, { headers: { Accept: 'application/json' } });
      if (r.ok && (await r.json()).ready) { location.reload(); return; }
    } catch { /* nouvel essai */ }
    setTimeout(tick, 2500);
  };
  setTimeout(tick, 2500);
}
// Sur téléphone, la rubrique active reste visible dans la barre qui défile.
{
  const nav = document.querySelector('nav');
  const on = nav && nav.querySelector('[aria-current]');
  if (on) nav.scrollLeft = on.offsetLeft - nav.offsetLeft - (nav.clientWidth - on.offsetWidth) / 2;
}
