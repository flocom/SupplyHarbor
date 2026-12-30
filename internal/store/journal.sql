-- Journal d'activité : ce qui s'est passé, en numéros et en codes, jamais une donnée de client.
CREATE TABLE journal (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  at         INTEGER NOT NULL,
  kind       TEXT NOT NULL,              -- lecture | suivi | commande | message | alerte | admin | relais
  op         TEXT NOT NULL DEFAULT '',   -- opération du fournisseur, ou nom de l'événement
  account_id INTEGER NOT NULL DEFAULT 0,
  shop_id    INTEGER NOT NULL DEFAULT 0,
  order_id   INTEGER NOT NULL DEFAULT 0,
  item       TEXT NOT NULL DEFAULT '',   -- numéro de produit ou référence de commande
  result     TEXT NOT NULL DEFAULT '',   -- ok | memoire | partagee | depannage | code d'erreur
  level      TEXT NOT NULL DEFAULT '',   -- ok | warn | bad | ''
  ms         INTEGER NOT NULL DEFAULT 0, -- durée pour la boutique, attente comprise
  net        INTEGER NOT NULL DEFAULT 0, -- durée passée chez le fournisseur, tous essais réunis
  tries      INTEGER NOT NULL DEFAULT 0, -- appels partis chez le fournisseur
  http       INTEGER NOT NULL DEFAULT 0,
  text       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX journal_at ON journal(at, id);
CREATE INDEX journal_order ON journal(order_id) WHERE order_id > 0;

-- Chaque changement d'une commande s'écrit tout seul, dans la même transaction que lui.
CREATE TRIGGER journal_order_state AFTER UPDATE OF state ON orders
WHEN new.state <> old.state AND new.state IN ('creee','payee','refusee','incertaine')
BEGIN
  INSERT INTO journal(at, kind, op, account_id, shop_id, order_id, item, result, level, text)
  VALUES(new.updated_at, 'commande', new.state, new.account_id, new.shop_id, new.id, new.reference, new.code,
    CASE new.state WHEN 'incertaine' THEN 'bad' WHEN 'refusee' THEN 'warn' ELSE 'ok' END, new.note);
END;
CREATE TRIGGER journal_order_status AFTER UPDATE OF supplier_status ON orders
WHEN new.supplier_status <> old.supplier_status AND new.supplier_status <> '' AND new.state = old.state
BEGIN
  INSERT INTO journal(at, kind, op, account_id, shop_id, order_id, item, text)
  VALUES(new.updated_at, 'commande', 'etat', new.account_id, new.shop_id, new.id, new.reference, new.supplier_status);
END;
CREATE TRIGGER journal_order_tracking AFTER UPDATE OF tracking ON orders
WHEN new.tracking <> old.tracking AND new.tracking <> ''
BEGIN
  INSERT INTO journal(at, kind, op, account_id, shop_id, order_id, item, level, text)
  VALUES(new.updated_at, 'commande', 'colis', new.account_id, new.shop_id, new.id, new.reference, 'ok', new.tracking);
END;

CREATE TRIGGER journal_hook_new AFTER INSERT ON webhooks WHEN new.state = 'unassigned'
BEGIN
  INSERT INTO journal(at, kind, op, account_id, item, result, level)
  VALUES(new.created_at, 'message', 'unassigned', new.account_id, CASE new.reference WHEN '' THEN new.order_number ELSE new.reference END, new.type, 'bad');
END;
CREATE TRIGGER journal_hook_state AFTER UPDATE OF state ON webhooks
WHEN new.state <> old.state AND new.state IN ('delivered','failed','expired')
BEGIN
  INSERT INTO journal(at, kind, op, account_id, shop_id, order_id, item, result, level, tries, text)
  VALUES(CASE WHEN new.done_at > 0 THEN new.done_at ELSE unixepoch() END, 'message', new.state, new.account_id, new.shop_id, new.order_id,
    CASE new.reference WHEN '' THEN new.order_number ELSE new.reference END, new.type,
    CASE new.state WHEN 'delivered' THEN 'ok' WHEN 'failed' THEN 'bad' ELSE '' END, new.attempts, new.last_error);
END;

CREATE TRIGGER journal_alert AFTER INSERT ON alerts
BEGIN
  INSERT INTO journal(at, kind, level, text) VALUES(new.created_at, 'alerte', 'warn', new.text);
END;
