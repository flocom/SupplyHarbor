# SupplyHarbor

SupplyHarbor est un relais entre vos boutiques WooCommerce (extension Encaisse) et vos fournisseurs
AliExpress et CJ Dropshipping. Il tourne sur votre serveur, dans un seul conteneur Docker.

Une seule application AliExpress et une seule clé par compte CJ suffisent pour toutes vos boutiques.
Le relais garde les accès, respecte les limites des fournisseurs et évite les commandes en double.

- [Installer](#installer)
- [Ajouter les comptes](#ajouter-les-comptes)
- [Ajouter une boutique](#ajouter-une-boutique)
- [Les achats](#les-achats)
- [Beaucoup de boutiques](#beaucoup-de-boutiques)
- [Sauvegarder et restaurer](#sauvegarder-et-restaurer)
- [Mettre à jour](#mettre-à-jour)
- [En cas de panne](#en-cas-de-panne)
- [Se connecter avec Cloudflare](#se-connecter-avec-cloudflare)
- [Doutes et limites connues](#doutes-et-limites-connues)

Le protocole est dans [docs/API.md](docs/API.md). Read this page [in English](README.md).

## Installer

Il faut un serveur ARM 64 bits (par exemple Oracle ARM) avec Docker, et un domaine géré par
Cloudflare. Il n'y a aucun fichier à modifier et aucune variable à remplir.

```bash
git clone https://github.com/flocom/SupplyHarbor.git && cd SupplyHarbor && docker compose up -d --build
```

```bash
docker compose logs
```

Les logs montrent un encadré avec une adresse temporaire et un code. Ouvrez l'adresse, saisissez le
code, puis suivez l'assistant :

1. **Choisir l'adresse définitive**, par exemple `supply.mondomaine.fr`.
   - *Automatique (conseillé)* : l'assistant donne le lien pour créer un jeton d'API Cloudflare. Il
     crée le tunnel, la route, l'enregistrement DNS et la connexion protégée. Il n'écrase jamais
     un enregistrement ou une protection qui existe déjà. Le jeton sert une fois et n'est pas gardé.
   - *Tunnel existant* : l'assistant affiche l'adresse locale à mettre dans votre tunnel, puis
     reconnaît votre domaine à la première visite.
2. **Donner votre e-mail.** Cloudflare n'ouvrira l'administration qu'à cette adresse. Il n'y a pas de
   mot de passe SupplyHarbor.
3. **Vérifier.** Le relais contrôle que l'adresse répond depuis Internet et que Cloudflare garde
   l'administration, puis ferme l'accès temporaire.

Avant de commencer, ouvrez une fois **Zero Trust** dans Cloudflare et choisissez un nom d'équipe.
L'offre gratuite suffit, mais Cloudflare peut demander un moyen de paiement.

Droits du jeton d'API Cloudflare, déjà cochés par le lien :

- **Cloudflare Tunnel : Modifier** ;
- **DNS : Modifier** ;
- **Zone : Lire**, pour lister vos domaines ;
- **Access: Apps and Policies : Modifier** ;
- **Access: Organizations, Identity Providers, and Groups : Lire**.

L'accès temporaire se ferme à la fin de l'installation, ou au bout de 60 minutes. Pour le rouvrir
avant la fin :

```bash
docker compose restart
```

Après 5 codes faux, un nouveau code apparaît dans les logs.

**Si l'adresse temporaire ne s'ouvre pas**, les logs donnent une commande SSH à lancer sur votre
ordinateur. Ouvrez ensuite <http://localhost:8787>.

## Ajouter les comptes

### AliExpress

1. Dans l'administration, ouvrez **Comptes** et copiez l'**adresse de retour**.
2. Dans la console AliExpress Open Platform, collez cette adresse dans votre application. Elle doit
   être strictement identique.
3. Dans le relais, ajoutez l'application (App Key et App Secret), puis un compte acheteur.
4. Cliquez sur **Connecter** et connectez-vous avec le bon acheteur. Le relais affiche l'acheteur
   obtenu et refuse d'en remplacer un autre par erreur. Si AliExpress ne confirme pas à quelle
   demande il répond, le compte reste désactivé : vérifiez l'acheteur affiché, puis activez-le.

Une application peut avoir plusieurs acheteurs. AliExpress impose une nouvelle connexion à date fixe :
le relais l'affiche et prévient 7, 3 et 1 jour avant.

### CJ Dropshipping

Donnez un nom et la clé API du compte. Le bouton **Tester** vérifie l'accès et règle la vitesse
annoncée par CJ.

CJ accepte **au plus 3 comptes différents par adresse IP sur 24 heures**. Le relais prévient au
troisième et bloque le quatrième avant tout appel. La seule solution est la liste blanche d'IP de CJ
(niveau 2 ou plus) : le relais affiche l'adresse IP à y mettre, sous la case « Liste blanche activée ».
Déclarez-la chez CJ, puis cochez la case.

Une clé remplacée compte encore 24 heures dans cette limite. Une nouvelle clé doit appartenir au même
compte CJ : pour un autre compte CJ, ajoutez un nouveau compte dans le relais.

CJ suspend l'accès après 30 jours sans achat. Le relais prévient au bout de 20 jours. Si l'accès est
suspendu, réactivez-le chez CJ, puis cliquez sur **J'ai réactivé**.

## Ajouter une boutique

1. Dans **Boutiques**, donnez un nom, l'adresse du site et un code court, par exemple `PPM`. Ce code
   est définitif : il précède toutes les références envoyées aux fournisseurs.
2. Importez les commandes encore ouvertes passées avant le relais : une ligne
   `référence;numéro fournisseur` par commande. Sans cela, leur suivi s'arrête.
3. Créez le **code de liaison** et collez-le dans Encaisse. Il n'est affiché qu'une fois.
4. Reliez les comptes AliExpress et CJ.

> Attendez qu'Encaisse sache parler au relais avant de relier un compte CJ. CJ n'accepte qu'une
> adresse de webhook par compte : dès qu'une boutique est reliée, le relais remplace l'ancienne.

Changer le compte d'une boutique ne touche que les nouvelles commandes. Les anciennes restent suivies
avec le compte qui les a passées.

## Les achats

Une nouvelle boutique ne peut rien acheter. Vous activez, dans cet ordre :

- **Achats** : la boutique peut passer des commandes. Celles de CJ restent des essais.
- **Mode réel CJ** : les commandes CJ deviennent réelles.
- **Débit du solde CJ** : la boutique peut payer avec le solde CJ. Sinon, la commande est créée et
  vous la payez dans CJ.

Des plafonds par jour, en nombre et en montant, existent par boutique et par compte. Les devises ne
s'additionnent pas : un achat dans une devise sans plafond est refusé dès qu'un autre plafond de
montant existe. Les essais CJ ne comptent pas.

L'**arrêt d'urgence** bloque tous les achats, ou ceux d'un seul compte. Un achat déjà envoyé se
termine.

### Commande incertaine

Si la connexion coupe pendant un achat, le relais ne sait pas si la commande existe. Il ne la renvoie
**jamais** tout seul.

- **CJ** : il la cherche avec sa référence, tout de suite puis pendant une demi-heure. S'il la
  trouve, tout est réglé.
- **AliExpress**, ou CJ sans réponse : regardez dans votre compte fournisseur, puis indiquez dans
  **Commandes** « créée », avec son numéro, ou « non créée ».

Ne choisissez « non créée » qu'après vérification : la boutique pourra alors recommander.

## Beaucoup de boutiques

Le relais accepte des dizaines de boutiques, plusieurs applications et acheteurs AliExpress, et plusieurs
comptes CJ. Chaque boutique utilise un compte par fournisseur.

**Pour économiser les appels**, reliez au même compte les boutiques qui vendent les mêmes produits : une
fiche lue par l'une sert aux autres pendant 30 minutes. **Activité** montre les appels faits et évités.

**Si la file est souvent pleine** (« busy »), le compte est trop sollicité :

- AliExpress : la limite porte sur l'application. Ajoutez une application, ou réduisez l'écart entre deux
  appels dans **Comptes** si AliExpress vous accorde plus d'un appel par seconde.
- CJ : le niveau du compte fixe la vitesse. **Tester** la relit.

**Si un fournisseur bloque ou tombe en panne**, les boutiques reçoivent la dernière fiche ou le dernier
frais de port connus, vieux de 2 heures et demie au plus. Jamais un ancien stock, un solde ou une commande.

## Sauvegarder et restaurer

Le relais fait une sauvegarde par jour dans son volume et garde les 7 dernières. **Un seul fichier suffit
pour tout remettre en place**, même sur un nouveau serveur : il n'y a pas de clé à garder à part.

Une sauvegarde contient donc tous vos accès AliExpress, CJ et boutiques. Rangez-la dans un endroit sûr et
ne l'envoyez à personne. Téléchargez-en une de temps en temps dans **Réglages** : si le serveur est
perdu, celles qu'il garde le sont aussi.

Copier les sauvegardes hors du serveur :

```bash
docker compose cp supplyharbor:/data/sauvegardes .
```

**Restaurer sur le même serveur.** La commande sans nom de fichier liste les sauvegardes.

```bash
docker compose stop
```

```bash
docker compose run --rm supplyharbor restaurer
```

```bash
docker compose run --rm supplyharbor restaurer supplyharbor-2026-01-31.db
```

```bash
docker compose up -d
```

**Restaurer sur un nouveau serveur**, avec le seul fichier de sauvegarde :

```bash
docker compose build
```

```bash
docker compose run --rm -T supplyharbor restaurer - < supplyharbor-2026-01-31.db
```

```bash
docker compose up -d
```

Après une restauration, l'arrêt d'urgence est posé : le relais ne connaît pas les commandes passées
depuis la sauvegarde. Vérifiez-les chez vos fournisseurs, importez-les, puis levez l'arrêt.
La base remplacée reste dans `/data/avant-restauration.db`. Le compteur des 3 comptes CJ repart aussi
de la sauvegarde : n'ajoutez pas de compte CJ pendant 24 heures.

Une sauvegarde faite avant la version 1.4.0 ne contient pas sa clé. Remettez d'abord le fichier de clé,
puis la sauvegarde :

```bash
docker compose run --rm -T supplyharbor restaurer-cle < cle-secrete.txt
```

> N'utilisez jamais `docker compose down -v` : l'option `-v` efface toutes les données.

## Mettre à jour

**Le relais se met à jour tout seul.** Chaque heure, il cherche une nouvelle version publiée sur
GitHub. Il la télécharge, contrôle son empreinte, termine les achats en cours, copie la base, puis
redémarre en quelques secondes. Si la nouvelle version ne démarre pas après 3 essais, il remet
l'ancienne avec sa base et vous prévient.

Dans **Réglages**, vous pouvez passer en manuel ou chercher une version tout de suite.

L'empreinte vient de GitHub, comme le programme : quiconque contrôle le compte GitHub du projet peut
donc publier une version. Protégez ce compte avec la double authentification.

Seul le relais se met à jour ainsi. Pour renouveler aussi `cloudflared` et l'image de base, lancez de
temps en temps :

```bash
git pull && docker compose up -d --build
```

Les données, les comptes et l'adresse restent en place. Les appels en cours se terminent avant
l'arrêt.

## En cas de panne

| Problème | Solution |
| --- | --- |
| Voir ce qui se passe | `docker compose logs --tail 100` |
| Administration refusée, ou ancien mot de passe oublié | `nouveau-code`, ci-dessous, affiche un code valable 15 minutes ; ouvrez ensuite `/acces` |
| « Ce nom de domaine n'est pas celui du relais » | vous n'utilisez pas l'adresse enregistrée |
| L'ancien domaine ne marche plus | la commande `adresse` ci-dessous |
| Boutique : « Signature refusée » | créez un nouveau code de liaison et collez-le dans Encaisse |
| Boutique : « Horodatage trop éloigné » | l'heure du serveur de la boutique est fausse |
| Lectures en pause | AliExpress a bloqué trop d'appels ; la pause se lève seule. Achats et suivi continuent |
| Webhooks en échec | **Webhooks**, puis **Relancer**. CJ ne renvoie pas un message perdu |
| « La clé ne correspond pas à la base » | restaurez une sauvegarde : elle contient la bonne clé |

```bash
docker compose exec supplyharbor supplyharbor nouveau-code
```

```bash
docker compose exec supplyharbor supplyharbor adresse https://supply.nouveaudomaine.fr
```

**Changer d'adresse** se fait dans **Réglages**. Il faut ensuite modifier l'adresse de retour chez
AliExpress et recoller un code de liaison dans chaque boutique. Les webhooks CJ suivent tout seuls.

**Activité** : le journal montre chaque demande de boutique, chaque changement de commande, les messages
CJ, les alertes et vos actions, avec l'heure, la durée, le compte et le résultat. Les erreurs sont
expliquées en français. Les lectures sont gardées 15 jours, le reste 90 jours.

**Alertes Telegram** (facultatif) : dans **Réglages**, donnez le jeton d'un robot et votre numéro de
conversation. Le relais envoie seulement des messages. Il ne touche pas aux réglages du robot, qui
peut donc déjà servir à une boutique.

## Se connecter avec Cloudflare

L'administration s'ouvre uniquement par Cloudflare Access. Cloudflare vérifie votre identité, avec votre
compte Cloudflare ou un code reçu par e-mail selon vos réglages Zero Trust. Il signe ensuite chaque
demande, et le relais contrôle cette signature à chaque page. Sans elle, l'administration reste fermée,
même pour quelqu'un qui atteindrait le relais sans passer par Cloudflare.

**Autoriser une autre personne :** dans Cloudflare Zero Trust, ouvrez l'application « SupplyHarbor » et
ajoutez son e-mail à la règle. Toute personne autorisée a tous les droits sur le relais.

**Créer l'application à la main** (si vous ne voulez pas donner de jeton) :

1. Dans Zero Trust, créez une application Access de type **Self-hosted**.
2. Domaine : votre adresse. Chemin : `admin`.
3. Règle : autoriser seulement votre e-mail.
4. Recopiez dans SupplyHarbor le nom d'équipe et l'identifiant **AUD** de l'application.

Ne protégez que ce chemin. Ceux-ci doivent rester ouverts, car ils ont leur propre contrôle :

- `/v1` : demandes des boutiques, signées ;
- `/oauth/callback` : retour d'AliExpress, accepté seulement pour l'administrateur connecté ;
- `/webhooks` : messages de CJ, signés ;
- `/acces` : accès de secours, ouvert par un code demandé sur le serveur ;
- `/static` et `/.well-known/supplyharbor` : style des pages et vérification de l'adresse.

**Relais installé avant la version 1.3.0 :** votre mot de passe marche encore après la mise à jour.
L'accueil propose de passer à Cloudflare. Une fois le passage vérifié, le mot de passe est effacé.

## Sécurité et données

- Les secrets sont chiffrés dans la base (AES-256-GCM) et jamais affichés ni écrits dans les logs. Les
  sauvegardes contiennent la clé : protégez-les comme un mot de passe.
- Aucun nom, aucune adresse et aucun téléphone de client n'est gardé en clair. Le relais retient les
  références, numéros, montants, états, dates et suivis. Le journal d'activité ne garde ni les mots
  recherchés ni les destinations. Un message CJ en attente est chiffré, puis
  effacé après sa livraison ou au bout de 7 jours.
- Le conteneur n'est pas administrateur, son système de fichiers est en lecture seule et son port
  n'est ouvert que sur le serveur lui-même.

## Doutes et limites connues

- **Longueur de référence AliExpress** : non documentée. Le relais s'arrête à 64 caractères, code de
  boutique compris.
- **Retour de `state` par AliExpress** : non documenté. Le relais marche avec ou sans.
- **Blocage AliExpress** : la limite porte sur l'application. Une pause touche donc tous les
  acheteurs de cette application, mais ni les autres applications ni CJ.
- **Codes d'erreur AliExpress** : la liste complète n'est pas publiée. Un code inconnu pendant un achat
  rend la commande incertaine au lieu de la refuser : au début, vous aurez peut-être quelques
  vérifications à faire à la main.
- **HTTP 429 de CJ** : il peut aussi vouloir dire « plus de points ». Dans ce cas, le relais ne
  réessaie pas.
- **Fenêtre des 3 comptes CJ** : le relais compte sur 24 heures glissantes, un peu plus strictement
  que CJ.
- **Référence rendue par CJ** : la documentation ne dit pas clairement sous quelle forme CJ rend la
  référence d'une commande créée par API. Sans confirmation de la référence, la commande reste
  incertaine.
- **Paiement automatique AliExpress** : si Encaisse demande `try_to_pay`, AliExpress peut débiter
  tout de suite. Les achats et les plafonds du relais s'y appliquent.

## Publier une version

Augmentez `Version` dans `internal/app/app.go`, puis fusionnez dans `main`. Si les tests passent,
GitHub publie la version, et les relais installés la prennent dans l'heure. Sans changement de
`Version`, rien n'est publié.

## Développer

```bash
go test -race ./...
```

Aucun test n'appelle un vrai service. Pour ajouter un fournisseur, écrivez un module qui respecte
l'interface de `internal/supplier/supplier.go`.
