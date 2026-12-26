# Protocole entre une boutique et le relais

Ce document sert à relier Encaisse, ou une autre extension, à SupplyHarbor. Il décrit le protocole.

## 1. Le code de liaison

L'administration donne un code par boutique, affiché une seule fois :

```
SH1.eyJ1IjoiaHR0cHM6Ly9zdXBwbHkuZXhlbXBsZS5mciIsImkiOiJzaF8…
```

Après `SH1.`, c'est du base64url (sans `=`) qui contient ce JSON :

| Clé | Contenu |
| --- | --- |
| `u` | adresse du relais, par exemple `https://supply.exemple.fr` |
| `i` | identifiant de la liaison |
| `s` | secret de la boutique, à garder chiffré et à ne jamais afficher |

Le même code sert pour AliExpress et pour CJ. Renouveler ou révoquer la liaison coupe l'ancien
code tout de suite. Si l'adresse du relais change, il faut un nouveau code.

## 2. Signer une demande

Toute demande vers `/v1/…` porte quatre en-têtes :

| En-tête | Contenu |
| --- | --- |
| `X-SH-Shop` | l'identifiant `i` |
| `X-SH-Timestamp` | l'heure Unix, en secondes |
| `X-SH-Nonce` | une valeur aléatoire à usage unique, de 16 à 64 caractères parmi `A-Z a-z 0-9 _ -` |
| `X-SH-Signature` | HMAC-SHA256 en hexadécimal, avec le secret `s` comme clé |

Le texte signé tient sur cinq lignes séparées par `\n`, sans retour à la ligne final :

```
horodatage
nonce
VERBE
chemin
SHA-256 du corps, en hexadécimal minuscule
```

Le chemin est ce qui suit le nom de domaine, paramètres compris : `/v1/cj/call`. Pour un GET, le
corps est vide : on signe le SHA-256 d'une chaîne vide.

Le relais accepte 5 minutes d'écart d'horloge, refuse un nonce déjà vu et compare en temps
constant.

### Exemple en PHP

<!-- exemple-php : ce code est exécuté par les tests -->
```php
function sh_sign( string $secret, string $timestamp, string $nonce, string $verb, string $path, string $body ): string {
	return hash_hmac( 'sha256', implode( "\n", array( $timestamp, $nonce, strtoupper( $verb ), $path, hash( 'sha256', $body ) ) ), $secret );
}
```

Vecteur de contrôle : secret `secret-de-test`, horodatage `1767225600`, nonce
`nonce-0123456789abcdef`, verbe `POST`, chemin `/v1/cj/call`, corps
`{"verb":"GET","path":"setting/get"}` → signature :

```
efe17b7a1f2b12fca4167847b008fec828c7db128f9c1fd07341c1302c9bc29e
```

Un client complet pour WordPress :

```php
function encaisse_relay_request( string $verb, string $path, ?array $data = null, int $timeout = 75 ) {
	$link  = encaisse_relay_link(); // array{url, id, secret} lu dans le code de liaison.
	$body  = null === $data ? '' : (string) wp_json_encode( $data, JSON_UNESCAPED_UNICODE | JSON_UNESCAPED_SLASHES );
	$time  = (string) time();
	$nonce = bin2hex( random_bytes( 16 ) );
	$res   = wp_remote_request(
		$link['url'] . $path,
		array(
			'method'  => $verb,
			'timeout' => $timeout,
			'body'    => 'GET' === $verb ? null : $body,
			'headers' => array(
				'Content-Type'   => 'application/json',
				'X-SH-Shop'      => $link['id'],
				'X-SH-Timestamp' => $time,
				'X-SH-Nonce'     => $nonce,
				'X-SH-Signature' => sh_sign( $link['secret'], $time, $nonce, $verb, $path, $body ),
			),
		)
	);
	if ( is_wp_error( $res ) ) {
		return $res; // Pour un achat : redemander plus tard avec la MÊME référence, jamais une nouvelle.
	}
	$json = json_decode( (string) wp_remote_retrieve_body( $res ), true );
	if ( isset( $json['relay_error'] ) ) {
		$e = $json['relay_error'];
		return new WP_Error( 'encaisse_relay_' . $e['code'], $e['message'], array( 'relay_code' => $e['code'], 'retry_after' => (int) $e['retry_after'] ) );
	}
	return array( 'http' => (int) wp_remote_retrieve_response_code( $res ), 'json' => $json );
}
```

## 3. Les trois adresses

### POST /v1/aliexpress/call

```json
{
  "method": "aliexpress.ds.product.get",
  "params": {"product_id": "1005001234567890", "ship_to_country": "FR", "target_currency": "EUR", "target_language": "FR"},
  "fresh": false,
  "priority": "customer",
  "meta": {}
}
```

`params` contient seulement les paramètres métier. Les objets restent des objets : le relais les
écrit en JSON. Le relais ajoute lui-même `app_key`, `timestamp`, `sign_method`, `sign`,
`access_token` ; ces noms, ainsi que `method`, `session` et `simplify`, sont refusés dans `params`.

Méthodes autorisées : `aliexpress.ds.product.get`, `aliexpress.ds.freight.query`,
`aliexpress.ds.text.search`, `aliexpress.ds.image.searchV2` (photo en base64, demande de 1 Mo au
plus), `aliexpress.ds.order.create`, `aliexpress.trade.ds.order.get`,
`aliexpress.ds.order.tracking.get`.

### POST /v1/cj/call

```json
{
  "verb": "POST",
  "path": "logistic/freightCalculate",
  "query": {},
  "body": {"startCountryCode": "CN", "endCountryCode": "FR", "products": [{"quantity": 1, "vid": "…"}]},
  "fresh": false,
  "priority": "normal",
  "meta": {}
}
```

`query` sert aux GET, `body` aux POST. Chemins autorisés :

- GET : `product/listV2`, `product/query`, `product/getCategory`, `product/variant/query`,
  `product/variant/queryByVid`, `product/stock/queryByVid`, `shopping/order/getOrderDetail`,
  `shopping/pay/getBalance`, `setting/get`
- POST : `product/addToMyProduct`, `logistic/freightCalculate`, `logistic/freightCalculateTip`,
  `shopping/order/createOrderV2`

`webhook/set` et les jetons sont réservés au relais.

### GET /v1/status

Décrit les comptes de la boutique. Un fournisseur sans compte vaut `null`.

```json
{
  "shop": {"code": "PPM", "name": "Ma boutique"},
  "purchases_enabled": true, "purchases_stopped": false,
  "cj_sandbox": false, "cj_balance_allowed": false, "time": 1767225600,
  "aliexpress": {"name": "Compte principal", "connected": true, "disabled": false, "suspended": false,
    "purchases_stopped": false, "queue": 3, "queue_shop": 1, "paused_until": null, "reconnect_before": 1772409600},
  "cj": {"name": "CJ 1", "connected": true, "disabled": false, "suspended": false,
    "purchases_stopped": false, "queue": 0, "queue_shop": 0, "paused_until": null,
    "points": {"remaining": 48210, "total": 50000, "at": 1767225500}}
}
```

### Champs communs

| Champ | Effet |
| --- | --- |
| `fresh` | `true` ignore les réponses gardées par le relais (voir plus bas) |
| `priority` | `customer` : un client attend, 5 s de file au plus ; sinon `normal` ou absent |
| `meta` | obligatoire pour un achat, voir plus bas |

**Réponses gardées.** Une bonne réponse sert à toutes les boutiques qui partagent le compte :

| Lecture | Durée | En dépannage |
| --- | --- | --- |
| fiches, variantes, frais de port, recherches | 30 minutes | jusqu'à 2 heures de plus |
| catégories CJ | 24 heures | jusqu'à 7 jours de plus |
| réglages CJ (`setting/get`) | 1 heure | jamais |
| stock CJ | 5 minutes | jamais |
| commandes, suivi, solde, erreurs | jamais | jamais |

« En dépannage » : si le fournisseur bloque, ne répond pas ou si la file est pleine, le relais rend
la dernière bonne réponse avec `X-SH-Stale: true` au lieu d'une erreur. Avec `fresh`, jamais.

Des demandes identiques faites en même temps ne donnent qu'un seul appel. Pour en profiter, posez les
questions de la même façon dans toutes les boutiques, et n'envoyez `fresh` que si c'est utile.

Ordre de la file : achat, client, suivi, port, produit, recherche. À priorité égale, les boutiques
passent à tour de rôle.

PHP écrit `[]` pour un tableau vide : le relais l'accepte partout où il attend un objet.

## 4. Les réponses

**Réponse du fournisseur.** Le relais rend son JSON et son statut HTTP tels quels. Il change deux
choses : la référence de commande, remise au format de la boutique, et l'`openId` de `setting/get`,
retiré parce qu'il sert à signer les webhooks du compte.

En-têtes ajoutés :

| En-tête | Quand |
| --- | --- |
| `Retry-After` | le fournisseur limite encore après les relances du relais |
| `X-SH-Order-State` | commandes : `creee`, `payee` ou `refusee` |
| `X-SH-Sandbox` | commandes CJ : `true` en mode d'essai |
| `X-SH-Cached` | réponse gardée par le relais |
| `X-SH-Stale` | réponse gardée plus ancienne, servie parce que le fournisseur bloque ou ne répond pas |

**Erreur du relais.** Le format est différent, impossible à confondre :

```json
{"relay_error": {"code": "busy", "message": "Trop de demandes en attente pour ce compte.", "retry_after": 12}}
```

`retry_after` est en secondes, ou `null`.

| Code | HTTP | Sens | Que faire |
| --- | --- | --- | --- |
| `bad_signature` | 401 | liaison inconnue, révoquée ou signature fausse | recoller un code de liaison |
| `clock_skew` | 401 | plus de 5 minutes d'écart | régler l'heure du serveur |
| `replayed` | 401 | nonce déjà utilisé | signer de nouveau |
| `bad_request`, `too_large`, `not_found` | 400, 413, 404 | demande mal formée | corriger le code |
| `forbidden_operation` | 403 | méthode ou chemin non autorisé | ne pas insister |
| `no_account` | 403 | aucun compte de ce fournisseur | relier un compte dans le relais |
| `account_disabled`, `account_missing` | 403 | compte désactivé ou supprimé | voir le relais |
| `account_disconnected` | 503 | compte à reconnecter, ou clé refusée | voir le relais |
| `account_suspended` | 503 | CJ a suspendu l'accès (1600014) | réactiver chez CJ, puis dans le relais |
| `cj_ip_limit` | 403 | 4e compte CJ en 24 h sur cette adresse IP | voir le relais |
| `busy` | 503 | file trop longue | réessayer après `retry_after` |
| `paused` | 503 | lectures en pause après des blocages, ou points CJ épuisés | réessayer après `retry_after` |
| `supplier_unreachable`, `supplier_unreadable` | 503 | panne du fournisseur | réessayer après `retry_after` |
| `stopping`, `internal` | 503 | le relais redémarre ou a un problème | réessayer après `retry_after` |
| `order_unknown` | 404 | commande inconnue de cette boutique | importer la commande si elle est ancienne |
| codes d'achat | — | voir la partie suivante | |

**Délais conseillés** côté boutique : 15 s avec `priority=customer`, 75 s pour une autre lecture,
100 s pour un achat. Cloudflare coupe de lui-même une réponse trop longue ; un achat continue quand
même dans le relais, et son résultat est gardé.

## 5. Les achats

Ce sont `aliexpress.ds.order.create` et `shopping/order/createOrderV2`.

```json
{
  "method": "aliexpress.ds.order.create",
  "params": {"param_place_order_request4_open_api_d_t_o": {"out_order_id": "mpp-1234-ab12cd34", "…": "…"}},
  "meta": {"expected_total": "23.90", "currency": "EUR", "order": "1234"}
}
```

| Champ de `meta` | Règle |
| --- | --- |
| `expected_total` | obligatoire, positif, avec un point décimal ; sert aux plafonds |
| `currency` | obligatoire, 3 lettres ; doit avoir un plafond dans le relais si des plafonds de montant existent |
| `order` | conseillé : le numéro WooCommerce, toujours le même pour une commande donnée |

**La référence** (`out_order_id` ou `orderNumber`) n'accepte que des lettres, des chiffres et
`# _ . / : -`. Le relais envoie `CODE-référence`. Longueur totale : 100 caractères chez CJ et 64 chez
AliExpress, qui ne publie pas sa limite.

**Une référence = une seule commande.**

- Déjà créée : le relais rend le résultat enregistré, sans rappeler le fournisseur.
- Refusée clairement par le fournisseur : la même référence peut être renvoyée, même corrigée.
- En cours, incertaine ou au contenu différent : refus, voir les codes.

`meta.order` protège d'un cas propre à Encaisse : sa référence AliExpress change quand on change de
transporteur. Tant qu'un envoi de la commande 1234 est en cours ou a un résultat inconnu, le relais
bloque tout autre envoi de cette commande au même fournisseur (`order_uncertain`).

| Code | HTTP | Sens | Que faire |
| --- | --- | --- | --- |
| `purchases_disabled` | 403 | achats non activés pour la boutique, ou mode réel coupé pendant l'attente | les activer dans le relais |
| `purchases_stopped` | 403 | arrêt d'urgence | voir le relais |
| `cap_reached` | 403 | plafond du jour | attendre demain ou relever le plafond |
| `paytype_forbidden` | 403 | `payType` 2 non autorisé, ou valeur inconnue | utiliser 3 ou l'autoriser |
| `missing_total`, `missing_reference`, `bad_reference` | 400 | demande incomplète | corriger |
| `reference_conflict` | 409 | référence déjà utilisée avec un autre contenu | vérifier la commande |
| `number_already_used` | 409 | le fournisseur a rendu une autre commande | vérifier dans le relais |
| `order_in_progress` | 409 | même référence en cours d'envoi | redemander après `retry_after` |
| `order_uncertain` | 409 | résultat inconnu | **ne jamais recommander** ; voir le relais |

Après `order_uncertain`, redemander la même référence est sans danger : le relais n'envoie rien tant
que le doute n'est pas levé, puis il rend le bon résultat.

**CJ.** `payType` 3 crée sans payer. `payType` 2 débite le solde et doit être autorisé pour la
boutique. Tant que le mode réel n'est pas activé, le relais impose `isSandbox=1` ; une boutique peut
toujours demander l'essai, jamais s'en affranchir. Quand CJ crée la commande sans pouvoir la payer
(1603001, 1604000), sa réponse d'erreur est rendue telle quelle avec `X-SH-Order-State: creee`. La
demande suivante avec la même référence rend un succès avec le numéro CJ.

**AliExpress.** `ds_extend_request.payment.try_to_pay` peut payer tout de suite. L'interrupteur
« achats » de la boutique et les plafonds s'y appliquent.

**Lire une commande.** `aliexpress.trade.ds.order.get`, `aliexpress.ds.order.tracking.get` et
`shopping/order/getOrderDetail` ne marchent que pour les commandes de la boutique, avec le compte
qui les a passées. Pour CJ, `orderId` peut être le numéro CJ ou la référence de la boutique.

## 6. Les webhooks CJ transmis

Le relais envoie un POST à l'adresse de la boutique (par défaut
`/wp-json/dbg/v1/cj-webhook`), avec le message de CJ en JSON :

- mêmes champs que CJ (`messageId`, `type`, `messageType`, `params`), sans `openId` ;
- référence de commande remise au format de la boutique ;
- si un message concerne plusieurs boutiques, chacune ne reçoit que ses références et ses numéros,
  avec l'état et le suivi : les autres champs sont retirés ;
- les quatre en-têtes `X-SH-…`, avec le même calcul que plus haut (verbe `POST`, chemin de
  l'adresse appelée, paramètres compris).

L'en-tête `sign` de CJ n'est pas transmis : le relais l'a déjà vérifié. Types transmis : `ORDER`,
`LOGISTIC`, `ORDERSPLIT`.

La boutique doit vérifier la signature, l'horodatage et le nonce, puis répondre 2xx. Toute autre
réponse déclenche une relance après 1 min, 5 min, 30 min, 2 h et 12 h. Un même message peut arriver
deux fois : dédupliquer avec `messageId`, comme Encaisse le fait déjà.
