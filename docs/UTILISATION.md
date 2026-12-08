# Guide d'utilisation

Ce guide décrit `ogs` du point de vue de l'exploitant : comment déclarer un site, l'appliquer et le faire
vivre. L'installation est traitée dans [`INSTALLATION.md`](INSTALLATION.md), les hooks dans
[`HOOKS.md`](HOOKS.md), les raisons des choix dans le [cahier des charges](CAHIER-DES-CHARGES.md).

## Le principe

Un projet est **un fichier YAML** dans `/etc/ogs/projects/<id>.yaml`. Il décrit ce que doit être le site :
son type d'application, ses domaines, ses bases, son PHP, ses tâches, ses services. `ogs` compare cette
description au système réel et calcule les étapes qui l'y amènent.

Tout ce qui n'est pas écrit dans le fichier est **déduit** : l'utilisateur Linux, le home, le docroot, le pool
PHP, le vhost, le certificat. Un fichier de dix lignes suffit à un site complet ; `ogs project export <id>`
montre la forme développée.

Chaque projet reçoit un **identifiant** dérivé de son host (`shop.fr` → `shopfr`), qui nomme tout ce qui lui
appartient : utilisateur et groupe, base, pool PHP, vhost, unités systemd, timers de ses tâches.

## Le cycle de travail

```sh
sudo ogs init                  # une fois par machine : /etc/ogs, base d'état, clé maître
sudo ogs doctor                # prérequis, droits, cohérence du parc

sudo ogs project create shop.fr --kind php-symfony   # écrit la déclaration, n'applique rien
sudo ogs plan shopfr           # ce qui changerait
sudo ogs apply shopfr          # l'applique, après confirmation
sudo ogs diff shopfr           # l'écart restant : « conforme » après un apply réussi
sudo ogs status                # vue d'ensemble du parc
```

`ogs apply` montre le plan de chaque projet visé **et celui du parc** — rotation des journaux, répertoires
d'exécution, supervision, pare-feu, purge des archives expirées —, puis demande une seule confirmation pour
le tout ; `--dry-run` montre les deux et n'applique rien. Un projet en échec n'arrête que lui : les autres
s'appliquent, puis le plan du parc. Sans `--yes`, en mode non interactif (`--non-interactive`, ou sans
terminal), `ogs apply` rend **9** dès qu'il y a quelque chose à confirmer — y compris quand seul le plan du parc
change : un cron qui comptait sur `ogs apply` pour purger les archives expirées doit passer `--yes`. `ogs apply -f <fichier>` n'applique qu'un projet déjà inscrit dans
`/etc/ogs/projects` : hors inventaire, il serait effacé des fichiers de parc au prochain apply d'un voisin.

`ogs site create` fait les trois premiers temps d'un coup : déclaration, plan, application ; une création
que la saga défait entière retire sa déclaration, et se relance telle quelle. Le fichier du
projet reste ensuite la référence : on l'édite à la main (ou par les commandes `ogs cron add`,
`ogs service add`…), puis on relance `ogs apply`. Rejouer un `apply` sans rien changer ne fait rien.

Une étape **critique** en échec (compte, pool, vhost) défait les précédentes. Une étape **non critique**
(base injoignable, certificat, démarrage d'un service) laisse le site en place avec un avertissement et le
code de retour 6.

> Pour essayer sans risque, tout fonctionne sans root avec `--prefix ./dev` : les chemins système sont
> décalés sous `./dev` et les commandes système simulées. `make dev-demo` en donne un exemple.

## Types d'application

| `--kind`         | Docroot            | Servi par                                          |
|------------------|--------------------|----------------------------------------------------|
| `static`         | `www`              | le serveur web seul                                |
| `php-plain`      | `www`              | PHP-FPM                                            |
| `php-prestashop` | `www`              | PHP-FPM, réglages PHP adaptés, `.htaccess` actifs  |
| `php-symfony`    | `www/public`       | PHP-FPM (`www/web` pour Symfony 3.4)               |
| `node`, `python`, `ruby`, `go`, `java` | — | un service supervisé, derrière un reverse-proxy |
| `custom`         | —                  | la commande de votre choix, supervisée de même    |

Le code applicatif se dépose dans `/home/<host>/www`. Les journaux sont sous
`/var/log/ogs-projects/<id>/`, accessibles depuis le home par le lien `~/logs`.

Le moteur web (Apache ou nginx) est un choix **de machine**, non de projet : `ogs` emploie celui qui est
installé, et `web.engine` dans `/etc/ogs/config.yaml` tranche si les deux le sont.

## Exemples, du plus simple au plus complet

### 1. Un site statique

```sh
sudo ogs site create vitrine.fr --kind static
```

Résultat : un utilisateur `vitrinefr`, un home `/home/vitrine.fr` et son `www/`, un vhost, un certificat
Let's Encrypt et la redirection HTTP → HTTPS. La déclaration écrite tient en quelques lignes :

```yaml
apiVersion: ogs/v1
kind: Project
metadata:
  name: vitrinefr
  host: vitrine.fr
spec:
  app:
    kind: static
```

`--tls=false` s'en passe (site interne, essai) ; `--self-signed` pose un certificat auto-signé.

### 2. Un site PHP avec une base

```sh
sudo ogs site create blog.fr --kind php-plain --php 8.3 --db mysql
sudo ogs secrets env blogfr          # DATABASE_URL, prête à coller dans la configuration
```

S'ajoutent un pool PHP-FPM dédié qui tourne sous l'identité du projet, le lien `~/.local/bin/php` vers
l'interpréteur choisi, une base `blogfr` et son utilisateur. Le mot de passe est généré une fois, scellé
dans le keystore, et n'est plus jamais changé sans `ogs db user rotate`.

Les versions de PHP proposées sont celles de `php.versions` dans `/etc/ogs/config.yaml` : 7.1 à 8.5 par
défaut, et y ajouter une version suffit à la gérer (D125). Sous MySQL, un projet en 7.1 ou 7.2 reçoit un
compte en `mysql_native_password`, que leur `mysqlnd` exige (D126).

Le compte de la base est limité en connexions simultanées (D127) : le pool PHP par défaut (12 workers)
donne 22 — chaque worker, service et tâche compte pour une connexion, et la moitié en sus, au moins 10, couvre les
pics et l'exploitation. Le plan l'annonce ; `maxConnections` dans la déclaration la remplace (exemple
au §6), et `ogs doctor` dit quand la somme des limites dépasse la capacité du serveur.

Changer de version de PHP plus tard :

```sh
sudo ogs php switch blogfr 8.4       # refusé si le composer.json ne l'accepte pas
```

### 3. Un Symfony avec alias, redirection, Messenger et tâche planifiée

```sh
sudo ogs site create shop.fr \
  --kind php-symfony --app-version 7.2 --php 8.4 \
  --alias www.shop.fr --redirect ancien-shop.fr \
  --db mysql --messenger async \
  --service symfony-messenger:async:3 \
  --cron "* * * * *:bin/console schedule:run"
```

- `www.shop.fr` est servi par le même vhost et couvert par le même certificat ;
- `ancien-shop.fr` reçoit un vhost de redirection permanente vers `shop.fr`, couvert lui aussi par le
  certificat. Tant que son DNS ne désigne pas la machine, l'autorité le refuse, et avec lui toute la
  demande : l'émission se replie alors sans lui, le site reste en HTTPS, et l'apply rend le code 6 en le
  nommant. Une redirection depuis une adresse IP n'entre jamais dans le certificat : son vhost reste en
  HTTP ;
- `--messenger async` crée dans RabbitMQ un vhost et un utilisateur, avec tous les droits sur ce vhost ;
  Messenger y déclare lui-même exchanges et files (`auto_setup`) et gère ses échecs par sa
  `retry_strategy` et son `failure_transport`. `ogs secrets env shopfr` donne alors aussi
  `MESSENGER_TRANSPORT_DSN`. Sous Symfony avant 4.1, sans Messenger, les services passent par
  `rabbitmq-consumer`, et ogs déclare un exchange direct, une file par transport et leurs bindings —
  files d'échec et exchange de rejet seulement par `ogs amqp messenger <id> --failed` ;
- `--service` démarre trois consommateurs de la file (voir [Les services](#les-services)) ;
- `--cron` pose une tâche chaque minute — un service et un timer systemd (voir
  [Les tâches planifiées](#les-tâches-planifiées)) —, sous l'utilisateur du projet, enveloppée dans
  `flock`, journalisée dans `~/logs/`.
  La tâche se place d'abord dans `www/` (ou dans son `workdir`) ; `bin/console …` et `php …` passent par
  `~/.local/bin/php`, sauf si la tâche fixe sa version par `php: "8.2"` (`ogs cron add --php 8.2`) — elle
  ne suit alors plus `ogs php switch`. Un script de `www/` s'écrit `./backup.sh` ou `scripts/backup.sh` :
  un nom nu (`curl`, `backup.sh`) est cherché dans le `PATH`, sauf s'il désigne un fichier du répertoire
  de travail — il y est alors résolu par compatibilité, et `apply` (code 6) comme `doctor` proposent
  `./backup.sh` (D101).

### 4. Une application Node

```sh
sudo ogs site create api.fr --kind node --runtime 22.14.0
```

Node est installé **pour ce projet** (par nvm, dans son home), l'application est lancée par une unité
systemd et le vhost devient un reverse-proxy. L'application écoute sur le socket Unix dont le chemin lui est
transmis par `SOCKET_PATH` — l'accès en est ainsi réservé au serveur web — et doit répondre avant que le
vhost ne soit écrit, pour ne jamais exposer une 502. Même logique pour `python`, `ruby` et `go` (un binaire
Go écoute sur un port local, borné à `127.0.0.1`).

```yaml
spec:
  app:
    kind: node
    runtime: 22.14.0
    entrypoint: server.js
    instances: 2
    env:
      NODE_ENV: production
    health:
      path: /healthz
      timeout: 30s
```

**Java** (D138) suit la même logique, pour une application lancée par `java -jar` — Spring Boot, un
uber-jar Quarkus, Micronaut :

```sh
sudo ogs site create api.fr --kind java --runtime 21-tem
# java 21-tem → 21.0.13.1+2-tem (dernière version publiée par SDKMAN)
```

```yaml
spec:
  app:
    kind: java
    runtime: 21.0.13.1+2-tem     # identifiant exact de SDKMAN, distribution comprise
    entrypoint: app.jar          # relatif à www/ ; app.jar par défaut
    env:
      JAVA_OPTS: -Xmx512m -Dspring.profiles.active=prod
```

- `--runtime` accepte un **alias** (D139) : `21` (Temurin par défaut), `21-tem`, `17-zulu`, `25-amzn`.
  ogs le résout **une seule fois**, à la création, vers la dernière version publiée par SDKMAN, et la
  déclaration ne porte que l'identifiant exact : le JDK ne change jamais de lui-même. Pour monter de
  version, `sudo ogs runtime install apifr 21` résout de nouveau et met la déclaration à jour, puis
  `ogs apply` bascule et redémarre. Un alias écrit à la main dans le YAML est refusé au plan (code 3), avec
  cette commande. Les distributions de la famille GraalVM (`graal`, `graalce`, `mandrel`, `nik`) sont
  numérotées d'après GraalVM et non d'après Java : elles exigent l'identifiant complet (`sdk list java`).
  SDKMAN injoignable : code 5, donner l'identifiant complet ;
- le JDK est installé **par SDKMAN dans le home du projet**, sous son identité, sans toucher à son
  `.bashrc` ; `~/.local/bin/java` le désigne. L'installateur de SDKMAN exige `curl`, `zip` et `unzip` sur
  la machine : sans eux, l'étape échoue en les nommant (code 6) ;
- l'unité lance `~/.local/bin/java $JAVA_OPTS -jar <entrypoint>` depuis `www/` ; `JAVA_OPTS` se règle dans
  `env` ou dans le fichier d'environnement (voir ci-dessous) ;
- l'application écoute **sur un port local**, comme Go : elle reçoit `PORT`, `HOST`, `LISTEN_ADDR`, et
  `SERVER_PORT`/`SERVER_ADDRESS`, que Spring Boot lit sans aucune configuration ;
- une application qui lit son port sous un autre nom le reçoit par une **référence** dans `env` (D141) —
  `${PORT}`, `${HOST}`, `${LISTEN_ADDR}`, ou `${SOCKET_PATH}` en mode socket —, qu'ogs développe en
  écrivant l'unité. Pour Metabase :

  ```yaml
      entrypoint: metabase.jar
      env:
        MB_JETTY_HOST: ${HOST}
        MB_JETTY_PORT: ${PORT}
  ```

  Cela vaut pour tous les types supervisés. Une variable que le mode d'écoute ne fournit pas (`${PORT}`
  sous `listen: socket`) fait refuser le plan du projet.

Un autre mode de lancement (classpath, script de démarrage) relève de `custom`.

### 5. Un service quelconque

Quand aucun type ne convient — un binaire Rust, un outil livré tout compilé —, `custom`
supervise la commande que vous écrivez, sans installer de runtime ni poser de lien :

```sh
sudo ogs site create outil.fr --kind custom --env-file \
    --command '/home/outil.fr/www/bin/serveur --listen ${LISTEN_ADDR}'
```

```yaml
spec:
  app:
    kind: custom
    command: /home/outil.fr/www/bin/serveur --listen ${LISTEN_ADDR}
    envFile: true            # branche /etc/ogs/env/outilfr.env
    instances: 1
    env:
      RUST_LOG: info
```

- **L'écoute** est un port local par défaut (`127.0.0.1:25xxx`) : ogs ne sait rien de la commande et ne
  peut pas compter sur elle pour lire `SOCKET_PATH`. `listen: socket` reste possible si elle le fait.
  L'adresse est transmise par `PORT`, `HOST` et `LISTEN_ADDR` (ou `SOCKET_PATH`), que systemd développe
  dans la commande — `${PORT}`, `${LISTEN_ADDR}`. Un `%` y est un spécificateur systemd (`%i` : numéro
  d'instance) ; un `%` littéral s'écrit `%%`.
- **La commande** commence par un chemin absolu, sur une seule ligne. `runtime` et `entrypoint` sont
  refusés : tout tient dans `command`.
- **Le fichier d'environnement** vit dans `/etc/ogs/env/<id>.env`, et nulle part ailleurs : systemd le lit
  en root avant de lancer le service, et un fichier placé dans le home pourrait être remplacé par un lien
  vers les secrets d'un voisin. ogs le crée vide en `0600 root:root` et **ne le réécrit jamais** ; une
  modification prend effet au redémarrage (`sudo ogs service restart outilfr`). Ses valeurs l'emportent
  sur celles de `env` — y compris sur `PORT` : ne l'y redéfinissez pas. Il est archivé chiffré et supprimé
  avec le projet. `envFile` vaut aussi pour `node`, `python`, `ruby`, `go` et `java`.
- Un démon **sans HTTP** (consommateur de file, worker) ne relève pas de ce type, qui est toujours exposé
  par le vhost : déclarez-le dans `spec.services`.

### 6. Un projet complet, écrit à la main

Pour un projet riche, le plus lisible est d'écrire le fichier directement, puis de le vérifier avant de le
déposer :

```sh
sudo ogs plan -f boutique.yaml       # calcule le plan sans rien écrire
sudo cp boutique.yaml /etc/ogs/projects/boutiquefr.yaml
sudo ogs amqp messenger boutiquefr --transport async --transport mails
sudo ogs apply boutiquefr
```

```yaml
apiVersion: ogs/v1
kind: Project
metadata:
  name: boutiquefr
  host: boutique.fr
  description: Boutique Symfony, statistiques et workers
spec:
  app:
    kind: php-symfony
    version: "7.2"

  domains:
    - name: boutique.fr
    - name: www.boutique.fr
      role: alias
    - name: ancienne-boutique.fr
      role: redirect
      target: boutique.fr
    - name: boutique-promo.fr            # une autre cible : son propre vhost de redirection (D119)
      role: redirect
      target: promo.boutique.example

  php:
    pools:
      - name: web
        version: "8.4"
        preset: large                    # ondemand, micro, small, medium, large, custom, ou un preset
                                         # de config.yaml ; absent, celui de la machine (D103)
        settings:
          php_admin_value[upload_max_filesize]: 64M
          request_terminate_timeout: ~   # valeur nulle : la clé héritée disparaît du pool
        allowFunctions: [proc_open]      # rouvre une fonction de php.pool.disableFunctions

  databases:
    - engine: mysql
      name: boutiquefr
      user: boutiquefr
      maxConnections: 60                 # connexions simultanées ; absent : calculé (D127), -1 : aucune
      extraUsers:
        - { user: boutiquefr_ro, privileges: readonly }   # limité à 10 par défaut
    - engine: postgres
      name: boutiquefr_stats
      user: boutiquefr_stats
      extensions: [pg_trgm]

  # « ogs amqp messenger » pose vhost, compte et permissions ; Messenger déclare lui-même ses files.
  amqp:
    vhost: boutiquefr
    user: boutiquefr

  crons:
    - name: planificateur
      schedule: "* * * * *"
      command: bin/console schedule:run
    - name: purge-nocturne
      schedule: "30 3 * * *"
      command: bin/console app:purge --no-interaction
      php: "8.2"                         # facultatif : /usr/bin/php8.2 au lieu du lien géré
      timezone: UTC                      # facultatif : fuseau de l'horaire (défaut : cron.timezone)

  services:
    - name: messenger-async
      template: symfony-messenger
      instances: 3
      params:
        transport: async
        memoryLimit: 256M
    - name: messenger-mails
      template: symfony-messenger
      params:
        transport: mails
    - name: export
      template: worker
      params:
        command: /home/boutique.fr/.local/bin/php bin/console app:export --watch

  mail:
    dkim:
      enabled: true                      # clé DKIM par domaine, à publier dans le DNS
      domains: [boutique.fr, mail.boutique.fr]  # défaut : les domaines primaires ; un domaine
                                         # d'envoi n'a pas à être servi par le site

  sudo:
    verbs: [start, stop, restart, status]  # « sudo ogs my restart » depuis le compte du projet
```

Ce qui est absent reste déduit : utilisateur, home, docroot `www/public`, vhosts principal et de
redirection — un par cible : `boutiquefr_redirect.conf` vers `boutique.fr`,
`boutiquefr_redirect-promo.boutique.example.conf` vers l'autre site —, certificat couvrant `boutique.fr`,
`www.boutique.fr` et les deux redirections. Une cible qui n'est pas un nom d'hôte (une URL), ou une boucle
de redirections, est écartée : le domaine part vers le premier domaine servi, et l'apply comme `doctor` le
signalent (code 6). Au premier apply qui honore une cible autre que le premier domaine, la redirection
change de destination, en 301 permanent : relire les `target` avant, les navigateurs gardant l'ancienne en
cache.

Tout site servi en HTTPS envoie `Strict-Transport-Security: max-age=31536000; includeSubDomains`. Un
sous-domaine servi en HTTP seul — ici ou ailleurs — devient injoignable pour qui a visité le domaine :
déclarer le vhost avec `options: { hstsSubdomains: false }`. Pour retirer HSTS, `hsts: false` envoie
`max-age=0`, qui efface la politique chez tout navigateur qui revient ; ne passer à `hsts: none` (plus
d'en-tête) qu'un an après, la durée que les navigateurs gardent la politique.

Le pool reçoit, sous la déclaration du projet, le socle d'ogs, les défauts de la machine
(`php.pool` de `/etc/ogs/config.yaml`), le preset et les réglages du type (D103). Quelques clés ne se
surchargent pas, quelle que soit leur casse — `user`, `group`, `listen` et les `listen.*` d'accès,
`slowlog`, `access.log`, `php_admin_value[error_log]`, `include`, `prefix` — : déclarées, elles sont
écartées et l'apply rend le code 6. Une valeur nulle (`~`, ou `clé:` sans valeur) **retire** la clé
héritée : avant D103, `clé:` valait une chaîne vide, qui s'écrit désormais `""`. Une clé ou une
valeur sur plusieurs lignes est refusée au plan du projet (code 3). Un site `php-plain` reçoit
`disable_functions` (exec, system, proc_open…), que `allowFunctions` rouvre fonction par fonction ; la liste
ne vaut que pour FPM, pas pour les tâches planifiées ni les services, qui lancent PHP en ligne de commande.

Ajouter un alias à un site en HTTPS ne lui retire jamais son HTTPS : le vhost garde le certificat en place
pour les noms qu'il couvre, et le nouveau nom, déclaré aussitôt, attend le sien — le port 80 sert son
challenge. Si l'émission échoue, le site reste servi en HTTPS sur ses anciens noms, et le code est 6.

### 7. Une préproduction

```sh
sudo ogs site clone shopfr --to prep          # copie aussi la base ; --with-data=false sinon
```

La préproduction reçoit l'identifiant `shopfrprep`, un host sous le domaine des préproductions
(`shop.<domaine>`, le domaine étant `environments.prep.domain` de `/etc/ogs/config.yaml`), son propre
utilisateur, ses propres bases et un pool PHP plus modeste. Elle est servie par le certificat wildcard partagé des
préproductions : aucun appel à l'autorité de certification.

Chaque base de la production garde son rôle dans la préproduction — la base principale reste principale,
une base de statistiques reste une base de rôle, avec son propre compte —, et un compte que deux bases
partagent dans la source le reste. Seule la **première** base reçoit les données : les autres sont créées
vides, et la sortie les nomme avec le remède (`ogs db dump` de la production, puis `ogs db restore` dans la
préproduction), code 6.

Le contenu de `www/` est recopié sans suivre aucun lien : un lien est recopié comme lien, et un `www` de
production remplacé par un lien fait refuser la copie. Seuls sont recopiés les fichiers du compte de
production : ce qui appartient à root ou à www-data est écarté et nommé dans la sortie, de même que les
fichiers spéciaux et ce qui se trouve au-delà de 1024 niveaux, et la commande rend alors le code 6. Ni les
ACL ni les attributs étendus ne sont reportés. Sur un projet adopté, rendre au compte de production les
fichiers déployés en root avant le premier clone.

Un Ctrl-C arrête la copie en chemin et rend le code 9 : la préproduction est créée, avec une partie du
contenu seulement, et la base n'est pas copiée. `ogs project delete shopfrprep` la retire avant un nouveau
clone.

**La copie ne retire de la production que ce qu'ogs en connaît, et le dit.** Recopiée telle quelle, la
configuration de l'application ferait travailler la préproduction sur la base et les files de la
production, avec ses identifiants, et donnerait au compte de préproduction ses secrets. D'où quatre règles :

- les fichiers où le type d'application range la configuration d'un environnement ne sont **pas
  recopiés** — pour Symfony `.env.local`, `.env.local.php`, `.env.<env>.local`, la clé du coffre
  (`config/secrets/<env>/*.decrypt.private.php`) et `app/config/parameters.yml` (3.4) ; pour Prestashop
  `app/config/parameters.php`, `parameters.yml` et `config/settings.inc.php` ; pour Node, Python, Ruby,
  Go, Java et `custom` `.env`, `.env.local`, `.env.<env>.local`, `.env.production`, `config/master.key`
  pour Rails, et pour Java `application*.properties` et `application*.yml` (à la racine de `www/` et sous
  `config/`) —, pas plus que le cache compilé depuis cette configuration (`var/cache`). Un autre nom que leur
  donne un lien physique ne l'est pas davantage, ou il est nommé s'il a été recopié avant qu'ogs ne les
  rencontre ;
- les secrets qu'ogs connaît de la production — les mots de passe qu'il a générés pour ses bases et son
  transport, les valeurs d'au moins douze caractères de son fichier d'environnement `/etc/ogs/env/<id>.env`
  (D75) — sont **masqués** partout ailleurs — `OGS-SECRET-RETIRE-xxx…`, de même longueur —, dans les
  fichiers recopiés comme dans la déclaration du projet (`spec.php.pools[].env`, `spec.app.env`, paramètres
  de service, commandes des tâches). Un fichier qui en porte un reste en place : un WordPress privé de son
  `wp-config.php` offrirait son assistant d'installation à qui visite la préproduction. Seul le secret est
  masqué : la chaîne qui le portait nomme encore l'utilisateur et la base de la production, auxquels elle
  ne se connecte plus ;
- dans la déclaration, la **racine** de la production (`/home/shop.fr`) est remplacée par celle de la
  préproduction : la commande d'une application `custom`, un répertoire de travail ;
- les **tâches et services** sont repris **désactivés** : sur une copie des données, une relance ou un envoi
  écrirait aux vrais clients. `ogs cron enable shopfrprep <tâche>` en réactive une ; un service se réactive
  en retirant son `enabled: false` de `/etc/ogs/projects/shopfrprep.yaml`, puis `ogs apply shopfrprep`.

**Le reste passe tel quel**, et la sortie le dit pour tout type d'application : un autre fichier de `www/` —
le `.env` versionné de Symfony, un fichier de `config/`, les sels d'un `wp-config.php` —, le contenu de la
base copiée (adresses et domaine du site, clés des modules de paiement, relais de courrier : pour Prestashop,
`ps_configuration` et `ps_shop_url`). La sortie nomme en outre, un à un, ce qu'ogs sait désigner :

- chaque fichier non recopié ou expurgé ;
- chaque **variable déclarée** reprise — `spec.php.pools[web].env.STRIPE_KEY` —, masquée ou non : elle
  parvient à l'application sans passer par sa configuration, et ogs n'en connaît pas le sens ;
- chaque **lien** dont la cible sort de la préproduction — absolue, ou relative et remontant au-delà de son
  home : la copie ne le suit pas, la préproduction le suivra, jusque dans le home de la production ;
- chaque secret qu'ogs n'a pas pu chercher — un mot de passe absent du keystore, sur un projet adopté ;
- pour Prestashop, un `install/` resté en place alors que la préproduction n'a aucune configuration :
  Prestashop y renverrait tout visiteur.

Chacun rend le code 6 : la préproduction est à revoir, et à configurer avec ses propres chaînes de connexion
(`ogs secrets env shopfrprep`) ; un hook `postCreate` qui écrit son `.env.local` le voit conservé. Le
fichier d'environnement de la production n'est jamais recopié : celui de la préproduction est créé vide.
`ogs site clone shopfr --to prep --dry-run` annonce ce que la copie retiendra, masquera et reprendra, et
quand le clone rendra le code 6.

La préproduction d'un projet groupé rejoint le groupe de la source (voir ci-dessous) : son home est
`/home/<groupe>/shop.<domaine>`, ses bases `<groupe>_shopfrprep`.

### 8. Plusieurs sites d'un même client : les groupes

```sh
sudo ogs site create shop.fr --kind php-symfony --db mysql --group betrancourt
sudo ogs site create blog.fr --kind php-plain   --db mysql --group betrancourt
```

Un **groupe** range les sites sous un même répertoire et un même préfixe de base (D135) :

| | sans groupe | `--group betrancourt` |
|---|---|---|
| home | `/home/shop.fr` | `/home/betrancourt/shop.fr` |
| base | `shopfr` | `betrancourt_shopfr` |
| compte Linux, compte de base, pool, vhost, unités | `shopfr` | `shopfr`, inchangés |

C'est un **rangement, pas un accès partagé** : chaque site garde son compte, son groupe Unix privé et son
cloisonnement, et un compte de base ne voit toujours que ses bases. Le répertoire du groupe appartient à
`root:root` en `0701` — le serveur web le traverse, personne d'autre que root ne l'énumère — et l'apply
rétablit ce régime s'il a été retouché ; un répertoire de ce nom tenu par un autre compte fait refuser la
création (code 4). Il disparaît avec le dernier site du groupe. `ogs project list` montre le groupe, et
`--group` se complète avec les groupes existants.

Le nom d'un groupe s'écrit `[a-z][a-z0-9]{1,15}` — ni souligné, ni tiret —, et ne peut pas être
l'identifiant d'un projet. **Le groupe se choisit à la création et ne change plus** : ogs ne déplace ni un
home ni une base (MySQL ne sait pas renommer une base). Ajouter ou changer `spec.group` dans la déclaration
d'un projet existant fait refuser son plan (code 3), sans gêner les autres projets. Un projet repris par
`ogs import` n'entre jamais dans un groupe.

### 9. Un même code Symfony pour plusieurs clients : les instances

```sh
sudo ogs site create app.alpha.example --kind php-symfony --id juris --db mysql \
  --messenger async --service symfony-messenger:async:2 \
  --cron "0 3 * * *:bin/console app:purge" \
  --instance alpha \
  --instance beta=app.beta.example \
  --instance gamma=app.gamma.example
```

Un projet **multi-instances** (D143) a un seul compte, un seul home, un seul `www/` — on déploie une fois —,
et pour chaque instance :

| | instance `beta` du projet `juris` |
|---|---|
| domaines, vhost | `app.beta.example`, vhost `juris_beta` |
| certificat | `juris-beta`, indépendant des autres |
| pool PHP | `juris_beta` |
| base et compte | `juris_beta` |
| vhost et compte AMQP | `juris_beta` |
| tâches, services | `<tâche>-beta`, `<service>-beta` : chaque tâche et chaque service tourne une fois par instance |
| variables | `/etc/ogs/env/juris.beta.env` (tâches, services) et `.fpm.conf` (pool), 0600 root |

`--instance alpha`, sans domaine, sert le host passé à `site create`. Les variables de chaque instance
arrivent à l'application **par le pool, les tâches et les workers**, jamais par le vhost, lisible de tous :
`OGS_INSTANCE`, `DATABASE_URL`, `MESSENGER_TRANSPORT_DSN`, et `APP_CACHE_DIR` / `APP_LOG_DIR` sous
`www/var/instances/<instance>/` — trois instances ne partagent ni cache ni journaux Symfony. Ces
variables réelles l'emportent sur les fichiers `.env` de Symfony, `.env.local.php` compris.

Variables propres à une instance, et instances ajoutées ou retirées ensuite :

```sh
sudo ogs instance add juris lebon app.lebon-avocats.fr --env APP_TENANT=lebon
sudo ogs apply juris
sudo ogs instance list juris
sudo ogs instance remove juris lebon     # la base reste : ogs db drop pour la supprimer
sudo ogs secrets env juris --instance beta
```

Les variables déclarées vivent dans `spec.instances[].env` (`ogs project edit`). Une tâche ou un service qui
ne doit tourner qu'une fois pour tout le projet porte `perInstance: false`. Au déploiement, ce qui dépend de
l'instance — migrations, `cache:clear` sous chaque `APP_CACHE_DIR` — se lance une fois par instance, avec
les variables de son fichier `.env`.

Limites : réservé au type `php-symfony` ; ni préproduction, ni `site clone`, ni projet repris par
`ogs import` ; journaux d'erreurs PHP et d'accès communs aux instances.

## Les services

Un service est un processus long — consommateur de file, worker — que systemd lance, supervise et relance
sous l'identité du projet. Chaque service est une **unité templatisée** : `ogs-<id>-<service>@.service`,
dont on démarre une ou plusieurs instances (`@1`, `@2`…). Toutes les unités d'un projet sont rattachées à
une cible `ogs-<id>.target`, activée au démarrage de la machine : les services repartent seuls après un
redémarrage.

Trois templates :

| Template            | Lance                                                    | Paramètre principal   |
|---------------------|----------------------------------------------------------|-----------------------|
| `symfony-messenger` | `bin/console messenger:consume <transport>` (Symfony ≥ 4.1) | `transport`        |
| `rabbitmq-consumer` | `bin/console rabbitmq:consumer <transport>` (Symfony 3.4) | `transport`          |
| `worker`            | une commande quelconque                                  | `command`             |

Les consommateurs Symfony s'arrêtent d'eux-mêmes au bout de `limit` messages (500), `timeLimit` secondes
(3600) ou `memoryLimit` de mémoire (128M), et systemd les relance aussitôt : c'est ce qui évite les fuites de
mémoire d'un processus PHP qui tourne des jours. Autres paramètres : `workdir`, `restartSec`, `stopTimeout`,
et `env.<VARIABLE>` pour passer une variable d'environnement.

**Un service :**

```sh
sudo ogs service add shopfr messenger-async --transport async --instances 2
sudo ogs apply shopfr
```

**Plusieurs services** se déclarent l'un après l'autre, chacun avec son nombre d'instances :

```sh
sudo ogs service add shopfr messenger-async --transport async --instances 3
sudo ogs service add shopfr messenger-mails --transport mails
sudo ogs service add shopfr export --template worker \
  --command "/home/shop.fr/.local/bin/php bin/console app:export --watch"
sudo ogs apply shopfr
```

```
PROJET  SERVICE          TEMPLATE           DÉCLARÉES  ACTIVES
shopfr  messenger-async  symfony-messenger  3          3
shopfr  messenger-mails  symfony-messenger  1          1
shopfr  export           worker             1          1
```

L'`apply` écrit les unités, active la cible et démarre les instances **avant** d'écrire le vhost, de sorte
que le site n'est jamais exposé avec une application qui n'a pas encore démarré. Une unité modifiée
(nouvelle limite mémoire, nouvelle commande) est redémarrée d'elle-même.

**Au quotidien :**

```sh
sudo ogs service list shopfr
sudo ogs service restart shopfr                  # tous les services du projet (start, stop aussi)
sudo ogs service scale shopfr messenger-async 5  # immédiat, sans toucher à la déclaration
sudo ogs service logs shopfr messenger-async -f   # flux de journalctl ; Ctrl-C pour sortir (code 9)
sudo ogs service remove shopfr export
```

`scale` agit tout de suite mais ne modifie pas le fichier : le prochain `apply` rétablit le nombre déclaré.
Pour un changement durable, modifier `instances` dans le YAML.

Depuis le compte du projet (après un déploiement, par exemple), l'utilisateur pilote ses propres services
sans être root, par une règle sudo restreinte à ces seules commandes :

```sh
sudo ogs my restart        # start, stop, restart, status
```

Les unités sont durcies : `/home` y est en lecture seule, hormis `www/var` du projet et son répertoire
d'exécution `/run/ogs/<id>`. Un worker qui doit écrire ailleurs échouera en « Read-only file system » —
écrire sous `www/var`.

### Maintenance du broker

Pour une intervention sur RabbitMQ, les consommateurs de file s'arrêtent et repartent d'une commande, sur
tout le parc ou sur les projets nommés (D136) :

```sh
sudo ogs amqp stop                  # tous les consommateurs du parc
sudo ogs amqp stop shopfr blogfr    # ceux de deux projets
sudo ogs amqp start                 # relance les instances activées
```

Seuls sont visés les services `symfony-messenger` et `rabbitmq-consumer` : ni l'application supervisée, ni
les `worker`, dont rien ne dit qu'ils lisent une file. L'arrêt est respecté par `apply`, qui ne les relance
pas ; il ne survit pas, en revanche, à un redémarrage de la machine — c'est un geste d'exploitation, pas une
déclaration (`enabled: false` l'est). `--dry-run` nomme les instances visées sans rien arrêter.

Quand le broker tourne **sur la machine** (`rabbitmq-server.service` installé), ogs pose et active une unité
`ogs-amqp.service` qui lui est liée (D137) : tout arrêt du broker — `systemctl stop`, ou le redémarrage
qu'apt fait à une mise à jour — arrête d'abord les consommateurs, pendant que le broker répond encore, et
son démarrage les relance après lui. Les workers ne bouclent plus sur un broker absent jusqu'à épuiser leurs
relances. Deux conséquences à connaître : un démarrage du broker relance **tous** les consommateurs activés,
y compris un worker arrêté par `ogs service stop` ; et `systemctl disable ogs-amqp` est respecté — le plan
le signale (code 6) sans la réactiver. Un broker en conteneur ou sur une autre machine n'est pas couvert :
passer alors par `ogs amqp stop|start`.

## Migrer depuis un ancien serveur

Deux situations, deux chemins :

- les sites **restent sur la machine** et `ogs` doit les prendre en main : `ogs import scan`, puis
  `ogs import adopt <id>`. Un projet adopté garde ses noms réels (compte, bases, pool, fichier du vhost —
  `spec.web.vhosts[].file` —, hôte des comptes de base). Une base n'est rattachée à un site que si son nom
  le désigne, lui seul, aux séparateurs près (`shop_fr` pour `shop.fr`, jamais `shopping`), et déclarée
  qu'avec le seul compte de son nom ; sinon elle reste hors gestion, et `import adopt` le dit, avec les
  bases qu'il déclare, avant de rien écrire : la déclarer à la main dans `spec.databases`. Le premier
  `ogs apply` d'un projet adopté refuse d'écraser ses fichiers d'origine, qu'`ogs` n'a pas écrits :
  `ogs apply <id> --force` les reprend en place, après les avoir sauvegardés ;
- les sites **changent de machine** : c'est une migration. Elle est décrite par un manifeste,
  rempli d'après le modèle [`migration.yaml`](migration.yaml), et exécutée par [`migrer.sh`](migrer.sh),
  sur la **nouvelle** machine et en root. La nouvelle machine tire fichiers et bases de l'ancienne par ssh : l'ancienne n'a besoin
  d'aucun accès à la nouvelle.

### Le manifeste

Copier le modèle **hors du dépôt** avant de le remplir — rempli, il porte les adresses des serveurs et les
noms des clients : `migrer.sh` exige donc son chemin (`-m`). Un bloc par site : où sont son code et ses données sur l'ancien serveur, ses bases, ses files RabbitMQ, ses
tâches et workers à arrêter, les fichiers de configuration à réécrire, la mise en maintenance, les
vérifications à rejouer — et sa **déclaration ogs complète**, déposée telle quelle dans
`/etc/ogs/projects/`. Les consignes de remplissage sont en tête du fichier.

Trois règles :

- **aucun secret** dans le manifeste. Les bases de l'ancien serveur sont lues en root par son socket local ;
  celles du nouveau sont créées par `ogs`, qui en génère les mots de passe. Une valeur `@ogs:DATABASE_URL`
  (ou `@ogs:DATABASE_URL#password`, `#name`, `#user`…) est remplacée par ce que rend `ogs secrets env` ;
- une valeur inconnue s'écrit `~ # À VÉRIFIER` : le script refuse le projet tant qu'il en reste une ;
- `ogs import scan -o yaml`, lancé sur l'**ancien** serveur (le binaire est statique), inventorie vhosts,
  pools, comptes, bases et crons sans rien modifier : un bon point de départ pour remplir chaque bloc.

### Le déroulé

```sh
M=/root/migration.yaml                     # la copie remplie du modèle
docs/migrer.sh -m $M controle vague:1                 # manifeste complet et cohérent
docs/migrer.sh -m $M prealables tous                  # outils, doctor, accès ssh, bases, TTL
docs/migrer.sh -m $M --executer declarer vague:1      # compte, pool, bases vides, vhost
docs/migrer.sh -m $M --executer synchroniser vague:1  # fichiers, bases, configuration — répétable
docs/migrer.sh -m $M verifier vague:1                 # vérifications, forcées vers la nouvelle IP
docs/migrer.sh -m $M --executer basculer vague:1      # dans la fenêtre de maintenance
docs/migrer.sh -m $M etat
```

**Sans `--executer`, rien n'est modifié** : chaque commande qui changerait quelque chose est affichée, et
seules les lectures sont faites. Les sites sont groupés par **vague**, une vague partageant une fenêtre de
maintenance ; commencer par une vague d'un petit site sans enjeu.

Avant tout dépôt, le script refuse un projet que la cible porte déjà sans que la migration l'ait déposé, ou
dont un autre projet — sur la cible, ou dans le manifeste — partage une base, un compte, un home ou un
domaine, la préproduction comprise ; il refuse aussi un compte, un home ou une base qui existe déjà sur la
cible. `prealables` passe les projets dont la bascule est engagée — leur DNS désigne déjà la cible — et
n'avertit que d'un domaine qui n'a encore aucune adresse.

- **Déclarer** dépose la déclaration **crons et services désactivés** : une tâche ne doit jamais tourner sur
  les deux serveurs à la fois. Avec `source.certificat` — le `live/` de certbot sur l'ancien serveur —, le
  certificat en place y est repris avant le premier apply (`ogs cert import`, voir plus bas) : le site est
  servi en HTTPS dès la vérification, et ogs le renouvelle ensuite lui-même. Sans lui, le certificat échoue
  tant que le DNS désigne l'ancien serveur — code 6, attendu ; une zone chez OVH l'obtient d'avance dès que
  ses identifiants la déclarent (`ogs cert dns-provider set <jeu> --zone <zone>`, voir plus bas).
- **Synchroniser** ne coupe rien : l'ancien serveur continue de servir. La rejouer la veille de la bascule
  réduit la dernière copie à presque rien. Une fois la bascule engagée, elle est **refusée** : la cible fait
  foi, et une nouvelle copie écraserait ce que les visiteurs y ont écrit.
- **Basculer** met l'ancien site en maintenance, attend que ses files RabbitMQ soient vides, arrête ses
  tâches et workers, fait la dernière copie, puis vérifie le nouveau site **avant** de toucher au DNS : en
  cas d'échec, l'ancien serveur est rétabli et les visiteurs n'ont rien vu. Le script attend ensuite que le
  DNS désigne la nouvelle machine — le changement d'enregistrement reste manuel —, réactive crons et
  services, et `ogs apply` émet le certificat. Une bascule interrompue se reprend en relançant la même
  commande, sans nouvelle copie si la dernière a été faite.
- **Retour** (`migrer.sh -m $M --executer retour <id>`), refusé sans bascule engagée, met le nouveau site en
  maintenance, y désactive tâches et services, les rétablit sur l'ancienne machine, **attend que le DNS la
  désigne de nouveau**, et seulement alors la sort de maintenance : pendant la propagation, les deux
  machines écriraient chacune de leur côté. Un `ogs apply` en échec sur la nouvelle machine ne bloque pas le
  retour : il le signale. Les données écrites sur la nouvelle machine depuis la bascule ne sont **pas**
  reportées.

`--sans-attente-dns` sert au domaine qui ne résoudra jamais exactement vers l'adresse du manifeste — CDN,
répartiteur : la propagation n'est plus attendue, c'est l'exploitant qui la constate, et le script la lui
fait confirmer **même sous `--oui`**. `--oui` dispense de confirmer une intention, jamais un fait que seul
l'exploitant peut observer ; une entrée standard fermée vaut refus.

Ce que le script ne fait pas : modifier le DNS, corriger les chemins absolus écrits en dur dans le code ou
la base (`chemins_en_dur`, listés par `controle`), et publier la nouvelle clé DKIM — `ogs` en génère une
neuve, à publier par `ogs mail dkim records <id>` **avant** la bascule, sous un sélecteur différent de
l'ancien. Abaisser le TTL des zones 48 h à l'avance, et prévenir les tiers qui filtrent sur l'adresse de
l'ancien serveur (`dependances_externes`).

## Les tâches planifiées

Chaque tâche de `spec.crons` devient une paire d'unités systemd, `ogs-<id>-cron-<nom>.service` et
`.timer` (D140) ; `/etc/cron.d` n'est plus employé. La déclaration garde la forme de cron : `schedule` a
ses cinq champs, qu'ogs traduit en `OnCalendar`.

- **Fuseau** : l'horaire est lu dans `Europe/Paris`, ou dans `cron.timezone` de `config.yaml`, ou dans le
  `timezone` de la tâche. La machine reste en UTC ; la tâche reçoit `TZ`, et `date` y dit l'heure de
  l'horaire. Changer `cron.timezone` réinterprète tout le parc au prochain apply.
- **Heure 2 refusée** hors UTC : au passage à l'heure d'été, systemd saute sans un mot une tâche fixée entre
  02:00 et 03:00. Un horaire dont le champ heure nomme 2 (`30 2 * * *`, `0 1-3 * * *`) est refusé par
  `ogs cron add` et par le plan du projet (code 3) ; `*` et `*/n` restent admis. `doctor` nomme les tâches
  concernées. Pour une tâche nocturne : `30 3 * * *`, ou `timezone: UTC`.
- **Exécution** : `/bin/sh -c`, depuis le répertoire de travail, sous `flock` — `ogs cron run` et le timer
  s'excluent. `lock: false` est accepté et sans effet : systemd ne relance jamais une tâche encore en
  cours. À la fin d'une tâche, systemd tue tout ce qu'elle a laissé en arrière-plan ; aucune session PAM
  n'est ouverte (ni `limits.conf`, ni `/etc/environment`).
- **Suivi** : `ogs cron list` donne le fuseau, la prochaine échéance et l'état — « en échec » quand la
  dernière exécution a raté ; `systemctl list-timers 'ogs-*'` le détaille. La sortie d'une tâche, stdout et
  stderr, va dans son journal, `/var/log/ogs-projects/<id>/cron-<nom>.log` (lien `~/logs` côté projet) :
  `ogs cron logs <id> <nom>` en affiche la fin, `-f` le suit. `journalctl -u ogs-<id>-cron-<nom>` ne montre
  que le démarrage et l'issue de chaque exécution.
- **Exécution immédiate** : `ogs cron run <id> <nom>` démarre le service de la tâche, celui que lance son
  timer, et affiche sa sortie au fil de l'eau ; le code de retour suit l'issue de la tâche. Une tâche déjà
  en cours n'est pas relancée (code 7) ; Ctrl-C arrête la tâche et tout ce qu'elle a lancé. Une tâche
  ajoutée ou modifiée s'exécute telle qu'appliquée : `ogs apply <id>` d'abord. Une tâche désactivée garde ses unités, timer arrêté. Un nom accentué est échappé dans le
  nom des unités, comme par `systemd-escape` (`tâche` → `t\xc3\xa2che`).
- **Migration** : le premier apply d'un projet pose ses timers et retire `/etc/cron.d/ogs-<id>` ; aucun
  timer ne démarre tant que ce fichier subsiste — retouché à la main, il ne part que sous `--force`. Le plan
  annonce le décalage : depuis une machine en UTC, une tâche part **une heure plus tôt l'hiver, deux
  l'été**. Déplacer d'abord les tâches fixées à l'heure 2 (`ogs doctor` les nomme).

## Autres opérations courantes

```sh
sudo ogs cert list                          # certificats et échéances (renouvellement automatique)
sudo ogs db dump shopfr                     # sauvegarde de la base
sudo ogs cron run shopfr planificateur      # exécuter une tâche tout de suite
sudo ogs cron logs shopfr planificateur -f  # suivre le journal d'une tâche
sudo ogs import scan                        # reprendre un serveur existant, en lecture seule
sudo ogs                                    # interface en mode texte
```

Toutes les commandes acceptent `-o json` ou `-o yaml`, et `man ogs-<commande>` détaille chacune.

### Script de déploiement commun

Si la machine porte `/opt/deploy.sh` (posé par le script d'installation du serveur), chaque projet reçoit
dans son home un lien `deploy.sh` vers lui et une configuration `deploy.conf` (D132), que l'utilisateur du
projet lance sous son compte :

```sh
cd ~ && ./deploy.sh                   # depuis le compte du projet ; -n pour une simulation
```

`deploy.conf` (0600, au compte du projet) est posé **une fois** : `FRAMEWORK` d'après le type
(`symfony`, `prestashop`, `auto` pour `php-plain`, `none` sinon), `BRANCH` (`main`, `preprod` en
préproduction), `ENVIRONNEMENT`. Il appartient ensuite au projet, qui y ajoute ses réglages et ses fonctions
`hook_<étape>` ; ogs ne le réécrit pas, même si le type ou la branche changent. Seules deux variables suivent
la déclaration à chaque apply : `SERVICE_CMD_STOP` et `SERVICE_CMD_START` sont posées **vides** tant que le
projet n'a ni service ni application supervisée — le script n'appelle alors pas `sudo ogs my stop|start`,
qui n'aurait rien à piloter —, et retirées quand un service apparaît, le défaut du script reprenant la main.
Une valeur non vide écrite par l'exploitant n'est jamais touchée.

Un `deploy.sh` qui n'est pas ce lien — le script propre d'un projet repris — reste en place, sans
avertissement. `ogs doctor` vérifie que `/opt/deploy.sh` n'est inscriptible que par root : il s'exécute sous
l'identité de tous les projets.

### Certificat repris d'un autre serveur

Pour migrer un site sans passer par une période en HTTP seul, la cible reprend le certificat que certbot
tient sur l'ancien serveur (`/etc/letsencrypt/live/<domaine>/`). Le site est servi en HTTPS avant la
bascule du DNS, sans aucune émission — une émission HTTP-01 échouerait, le DNS désignant encore l'ancien
serveur :

```sh
scp ancien:/etc/letsencrypt/live/shop.fr/{fullchain,privkey}.pem /root/shop.fr/
sudo ogs site create shop.fr --kind php-symfony --alias www.shop.fr \
    --cert /root/shop.fr/fullchain.pem --key /root/shop.fr/privkey.pem
# … reprise des données, vérification (curl --resolve shop.fr:443:<ip de la cible> …), bascule du DNS
```

Pour un site déjà créé : `sudo ogs cert import shopfr --cert … --key …`, puis `sudo ogs apply shopfr`.
Un certificat déjà présent n'est remplacé que sous `--force`, après sauvegarde dans `/var/lib/ogs/backups`.

ogs traite ensuite ce certificat comme les siens : il le renouvelle par son propre compte ACME trente jours
avant l'échéance, ce qui suppose que le DNS ait basculé d'ici là. Une clé chiffrée ou dépareillée, un
certificat échu, de test ou auto-signé sont refusés (code 3) ; une échéance proche, un nom non couvert ou
une chaîne non vérifiable sont signalés (code 6), le certificat posé quand même. Après la bascule,
désactiver certbot sur l'ancien serveur : ses renouvellements y échoueraient.

### Certificats par le DNS

Un certificat passe par le challenge DNS-01, sans rien changer à la déclaration du projet, dès que **tous**
ses noms relèvent d'une zone dont ogs a les identifiants. Il s'obtient alors avant que le DNS ne désigne la
machine, et se replie sur HTTP-01 si l'API du provider échoue (code 6, pour le signaler). Un jeu
d'identifiants par compte OVH, ou par jeton restreint à une zone :

```sh
sudo ogs cert dns-provider set client-a --zone client-a.fr --zone client-a.com --application-key AK
sudo ogs cert dns-provider set client-b --zone client-b.fr --client-id CI
sudo ogs cert dns-provider list             # jeux et zones, jamais les identifiants
```

Les secrets sont demandés ensuite. Relancer `set` sans `--zone` renouvelle les clés et garde les zones. Un
jeu sans zone — l'ancien `ovh` du wildcard de préproduction — ne sert qu'un certificat qui demande
`challenge: dns-01`, ou le désigne par `dnsCredentials: <jeu>` dans `spec.certificates`.

`ogs db dump -O <fichier>` et `ogs db restore -i <fichier>` n'écrivent ni ne lisent à travers un lien qu'un
autre compte que root aurait pu poser — celui d'un home, par exemple —, ni dans un tube nommé ou un
périphérique : la commande est refusée, et ce qui occupe le chemin laissé en place. La sauvegarde est créée
en `0600`, au compte de root. `/dev/stdout`, `/dev/null` et `/dev/stdin` restent admis.

## Fichiers retouchés et `--force`

Chaque fichier qu'`ogs` écrit porte un en-tête qui nomme son projet et l'empreinte de son contenu. C'est ce
en-tête, jamais le nom du fichier, qui dit à qui il appartient : un vhost ou un pool posé à la main selon la
convention de nommage d'un projet — `shop_maintenance.conf` à côté de `shop.conf` — n'est pas à ce projet,
et son apply ne le retire pas.

| Le fichier | à l'écriture | au retrait (fichier devenu inutile) |
|---|---|---|
| écrit par ogs, intact | réécrit | retiré |
| écrit par ogs, retouché à la main | refusé sans `--force` ; sous `--force`, sauvegardé puis réécrit | refusé sans `--force` ; sous `--force`, sauvegardé puis retiré |
| sans en-tête d'ogs | refusé sans `--force` ; sous `--force`, sauvegardé puis repris | jamais retiré |
| écrit par ogs pour un autre projet | refusé, `--force` compris (code 4) | jamais retiré |

Un retrait refusé ne défait rien : l'apply aboutit, rend le code 6 et nomme le fichier, en trop mais non
en défaut. Les sauvegardes vont dans `/var/lib/ogs/backups`, jamais à côté de l'original, sans jamais en
écraser une autre. `--force` ne lève pas davantage les gardes du pare-feu, qui ont leur propre option
(`ogs firewall … --allow-lockout`, voir [`INSTALLATION.md`](INSTALLATION.md)).

## Supprimer et restaurer

```sh
sudo ogs project delete shopfr              # archive complète, puis suppression
sudo ogs project delete shopfr --keep-data  # retire la configuration, garde bases, fichiers et compte
sudo ogs project restore /var/lib/ogs/archives/shopfr-20260823-143000.tar.zst
```

Une restauration qui ne rend pas tout ce que l'archive porte — une base non rechargée, le fichier
d'environnement, un certificat — rend le code 6 et nomme chaque manque avec son remède. Une base se recharge
ensuite depuis l'archive, sans outil à installer :

```sh
sudo ogs db restore shopfr shopfr --from-archive /var/lib/ogs/archives/shopfr-20260823-143000.tar.zst
```

Un fichier d'environnement que la restauration n'a pas pu écrire reste scellé au keystore ;
`sudo sh -c 'umask 077 && ogs secrets show shopfr app/envfile > /etc/ogs/env/shopfr.env'` le rend tel quel,
en 0600.

Les services du projet, son attente de disponibilité et ses tâches planifiées ne démarrent qu'une fois le
home et les bases rendus. Une restauration **interrompue** — un apply en échec, un Ctrl+C — laisse le projet
déclaré et le dit ; une fois la cause levée, elle se reprend là où elle s'est arrêtée, sur la même archive et
la déclaration intacte, ou s'abandonne par `ogs project delete` :

```sh
sudo ogs project restore --resume /var/lib/ogs/archives/shopfr-20260823-143000.tar.zst
```

Les sauvegardes de bases sont rangées sous leur moteur dans l'archive. Quand deux bases d'un projet portent
le même nom — une base MySQL et une base PostgreSQL au nom du projet —, une commande les désigne par
`<moteur>:<base>` : `sudo ogs db restore shopfr postgres:shopfr --from-archive …`.

**Avant la confirmation**, la suppression énumère ensemble tout ce qui la refuse, chaque refus avec ce qui le
lève ; le code est celui du premier :

- une racine qu'un autre projet partage, englobe ou contient, une racine liée ou qui n'appartient pas au
  compte, un point de montage sous le home ou sous les journaux — rien ne lève ces refus : un partage monté
  serait vidé pour tous ceux qui s'en servent ;
- un fichier de configuration qu'`ogs` n'a pas écrit (sans son en-tête, illisible, ou lien vers un fichier hors du projet), et qui désigne peut-être son compte ou
  son home — le vhost d'origine d'un site adopté : `ogs apply <id> --force` le confie à `ogs`, qui le
  réécrit à son nom après l'avoir sauvegardé ;
- le compte d'un projet qu'`ogs` n'a pas créé, et les bases d'un projet adopté : `--force`, qui les nomme
  avant la confirmation ;
- une base qu'elle ne pourrait pas sauvegarder : `--no-dump`. Un dump qui échoue en chemin abandonne la
  suppression, rien n'étant retiré.

Une interruption (Ctrl-C) reçue avant le premier retrait abandonne la suppression, retire l'archive et
relance les services, code 9 ; reçue après, elle laisse la suppression aller à son terme — un home effacé
sous un compte encore vivant serait le pire des états. Les refus sont éprouvés une seconde fois, l'archive
faite : un partage monté pendant l'archivage fait encore renoncer, archive retirée et services relancés.
`--dry-run` est refusé : `project delete` ne sait pas simuler.

Le **certificat** du projet part avec lui, une fois le serveur web rechargé ; l'archive en garde une copie
scellée, clé privée comprise, que la restauration remet en place. Un certificat qu'un autre projet déclare
sous le même nom reste. Les **numéros** de pool et les ports applicatifs reviennent à leur plage, et les
**secrets** quittent le keystore — sauf ceux qui prouvent une base, un compte ou un vhost AMQP resté en
place, qui partiront avec eux. Le **fichier d'environnement** `/etc/ogs/env/<id>.env` part aussi, sa copie
scellée dans l'archive ; sous `--purge`, il n'en reste rien, et la confirmation le nomme. `--keep-data`, qui
garde données et contenu, le laisse en place, comme tous les secrets du projet.

Le **compte** emporte ce qu'il avait posé hors d'`ogs` : sa crontab personnelle et ses tâches at, recopiées
dans l'archive (`user/crontab`, `user/at/<n>`) puis retirées, son linger, et les fichiers que son UID tient
dans `/tmp`, `/var/tmp` et `/dev/shm` — `useradd` redonne l'UID libéré au compte suivant, qui les aurait
reçus. Chaque retrait est nommé ; ce qui reste — un point de montage, une crontab illisible — l'est aussi,
code 6. Le **groupe** ne part que s'il est celui du compte et que personne d'autre n'en est membre : sinon il
reste, nommé, code 6. Sous `--keep-data`, le compte et tout cela restent. La restauration ne repose ni la
crontab ni les tâches at : elles sont dans l'archive.

La restauration recrée le projet — refusée s'il existe déjà —, applique sa déclaration, puis remet son home
tel que l'utilisateur l'avait laissé, chaque fichier rendu à qui le possédait ; ce qui n'était pas à
l'utilisateur revient à root. Un `authorized_keys` qu'il avait posé, un script à la place du lien `php`
restent en place : l'apply suivant les signale (code 6) sans les remplacer. Il faut la même clé maître.

`--dry-run` montre ce que ferait une commande qui sait simuler — `apply`, `site create`, `project create`,
`cron add`, `php switch`… — sans rien toucher : ni fichier, ni compte, ni hook. Une commande qui ne le sait
pas — `project delete`, `project restore`, `cert renew`… — refuse l'option (code 2) plutôt que de l'ignorer.

## Codes de retour

| Code | Sens                                     | Code | Sens                          |
|------|------------------------------------------|------|-------------------------------|
| 0    | succès                                   | 5    | dépendance absente            |
| 1    | erreur                                   | 6    | succès partiel, ou écart détecté |
| 2    | usage                                    | 7    | verrou indisponible           |
| 3    | validation                               | 8    | privilèges insuffisants       |
| 4    | conflit                                  | 9    | annulé                        |

Le **2** couvre aussi `--dry-run` demandé à une commande qui ne sait pas simuler, et une entrée de
`db restore -i` refusée. Le **4** est aussi le fichier d'un autre projet, que `--force` ne lève pas. Le **6**
est le code d'un certificat émis en partie, d'un retrait refusé, d'une copie de clone qui a écarté ou nommé
quelque chose. Le **9** est un refus à la confirmation, ou une interruption — notamment pendant le calcul
d'un plan, pendant une suppression avant son point de non-retour ou pendant la copie d'un clone.
