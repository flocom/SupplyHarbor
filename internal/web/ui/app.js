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
// Filtres du journal : <form data-auto> part dès qu'un choix change, sauf dans le panneau du téléphone.
// Une date tapée au clavier change à chaque chiffre : elle part quand on quitte le champ, ou par Entrée.
for (const f of document.querySelectorAll('form[data-auto]')) {
  const go = () => { if (!f.matches(':popover-open')) f.requestSubmit(); };
  let typing = false;
  f.dataset.ready = '';
  f.addEventListener('keydown', (e) => { if (e.target.type === 'date') typing = true; });
  f.addEventListener('pointerdown', () => { typing = false; });
  f.addEventListener('change', (e) => { if (e.target.type !== 'date' || !typing) go(); });
  f.addEventListener('focusout', (e) => {
    if (e.target.type === 'date' && typing && e.target.value !== e.target.defaultValue) go();
    typing = false;
  });
}
// La puce active d'une longue rangée reste visible.
for (const c of document.querySelectorAll('.chips')) {
  const on = c.querySelector('[aria-current]');
  if (on) c.scrollLeft = on.offsetLeft - (c.clientWidth - on.offsetWidth) / 2;
}
// Journal en direct : la page se relit toutes les 15 secondes, sauf si une ligne est ouverte ou si
// l'on a déjà défilé, pour ne rien déplacer sous les yeux.
const feed = document.querySelector('[data-live]');
if (feed) {
  const sign = document.querySelector('.live');
  const say = (on, text) => {
    if (!sign) return;
    sign.hidden = false;
    sign.classList.toggle('still', !on);
    sign.lastElementChild.textContent = text || (on ? 'En direct' : 'En pause pendant la lecture');
  };
  // Rien ne bouge pendant qu'une ligne est ouverte, atteinte au clavier ou en cours de copie.
  const calm = () => !feed.querySelector('details[open]') && scrollY < 200 && !feed.contains(document.activeElement) && getSelection().isCollapsed;
  let lost = false;
  const show = () => { if (!lost) say(calm()); };
  const refresh = async () => {
    if (document.visibilityState !== 'visible' || !calm()) return;
    try {
      const r = await fetch(location.href, { redirect: 'error' });
      if (!r.ok) throw new Error(r.status);
      const page = new DOMParser().parseFromString(await r.text(), 'text/html');
      lost = false;
      show();
      if (!calm()) return;
      for (const part of ['#journal', '.today']) {
        const [old, fresh] = [document.querySelector(part), page.querySelector(part)];
        if (old && fresh) old.replaceChildren(...fresh.childNodes);
      }
    } catch { // Relais arrêté, ou connexion Cloudflare expirée.
      lost = true;
      say(false, 'Plus de nouvelles du relais : rechargez la page');
    }
  };
  say(true);
  setInterval(refresh, 15000);
  document.addEventListener('visibilitychange', refresh);
  feed.addEventListener('toggle', show, true);
  feed.addEventListener('focusin', show);
  feed.addEventListener('focusout', () => setTimeout(show, 0));
  addEventListener('scroll', show, { passive: true });
}
