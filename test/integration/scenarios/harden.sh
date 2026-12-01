#!/bin/bash
# Éprouve « ogs harden » sur un système où les services tournent réellement.
#
# Le risque de cette commande n'est pas de mal appliquer des droits : c'est de
# couper un service qui lisait sa configuration sous une identité non-root. Le
# scénario vérifie donc l'effet voulu — un utilisateur de projet ne voit plus
# rien — et l'absence d'effet de bord : le site est toujours servi, PHP lit
# toujours son php.ini, les clients de bases se connectent toujours, le timer d'une tâche
# déclenche toujours.
set -uo pipefail
. /scenarios/lib.sh

echo "=== scénario : durcissement des droits de /etc et de /home ==="
version=$(version_php)

# Les serveurs sont démarrés avant : on veut constater qu'ils survivent.
mkdir -p /run/mysqld && chown mysql:mysql /run/mysqld
mariadbd-safe --skip-syslog >/tmp/mariadb.log 2>&1 &
pg_ctlcluster "$(ls /etc/postgresql | head -1)" main start >/dev/null 2>&1
su - postgres -c "createuser --superuser root" 2>/dev/null
for _ in $(seq 1 30); do mariadb -e 'SELECT 1' >/dev/null 2>&1 && break; sleep 1; done

ogs init --quiet
choisir_moteur apache
# Un répertoire de configuration d'un agent de métriques, pour éprouver un cas
# où le service tourne sous sa propre identité.
mkdir -p /etc/telegraf && chmod 0755 /etc/telegraf
printf 'token = "secret-de-metriques"\n' > /etc/telegraf/telegraf.conf
chmod 0644 /etc/telegraf/telegraf.conf
groupadd -r telegraf 2>/dev/null
# Un fichier d'authentification comme les guides le rangent : les workers, sous
# www-data, l'ouvrent à chaque requête — non le maître au chargement.
printf 'alice:$apr1$essai$0123456789abcdefghijkl\n' > /etc/nginx/ogs-essai.htpasswd
chmod 0644 /etc/nginx/ogs-essai.htpasswd

ogs site create shop.fr --kind php-symfony --app-version 6.4 --php "$version" \
    --db mysql --tls=false --yes >/dev/null 2>&1
ogs cron add shopfr horodate --schedule "* * * * *" --command "/bin/date -Iseconds" >/dev/null
ogs apply shopfr --yes >/dev/null 2>&1
mkdir -p /home/shop.fr/www/public
printf '<?php echo "php ", PHP_VERSION, " ini=", php_ini_loaded_file() ? "oui" : "non";' \
    > /home/shop.fr/www/public/index.php
chown -R shopfr:shopfr /home/shop.fr/www
gpasswd -a www-data shopfr >/dev/null
systemctl restart apache2 "php$version-fpm"
sleep 2

echo
echo "--- avant : ce qu'un utilisateur de projet peut voir ---"
for d in /etc/nginx /etc/apache2 /etc/mysql /etc/ogs /etc/telegraf /etc/cron.d; do
    [ -d "$d" ] || continue
    if su -s /bin/sh shopfr -c "ls $d" >/dev/null 2>&1; then
        echo "  $d : LISIBLE ($(stat -c %a "$d"))"
    else
        echo "  $d : fermé ($(stat -c %a "$d"))"
    fi
done
# La racine des homes donne la carte du parc d'un seul « ls » (D60).
echo "  /home : $(stat -c %a /home) — $(su -s /bin/sh shopfr -c 'ls /home' 2>/dev/null | tr '\n' ' ')"
if ! su -s /bin/sh shopfr -c 'ls /home' >/dev/null 2>&1; then
    echo "ÉCHEC : le scénario devait partir d'un /home énumérable"
    exit 1
fi

# Le jeton de l'agent est-il lisible ?
if su -s /bin/sh shopfr -c 'cat /etc/telegraf/telegraf.conf' 2>/dev/null | grep -q secret; then
    echo "  le jeton de métriques est lisible par le projet"
else
    echo "ÉCHEC : le scénario devait partir d'une configuration ouverte"
    exit 1
fi

echo
echo "--- rapport ---"
# La sortie est capturée avant d'être tronquée : « ogs harden | head » ferme le
# tube dès la vingtième ligne, et ogs meurt d'un SIGPIPE — le code observé était
# alors 141, non celui de la commande. Une cible de plus dans la table suffisait
# à faire échouer ce contrôle sans que rien n'ait changé au comportement.
sortie=$(ogs harden 2>&1)
code=$?
echo "$sortie" | head -20
echo "code de retour : $code (6 attendu : il reste à restreindre)"
if [ "$code" != "6" ]; then
    echo "ÉCHEC : le rapport doit rendre le code 6 tant qu'il reste des droits à restreindre"
    exit 1
fi

echo
echo "--- un répertoire déjà plus strict ne doit pas être desserré ---"
chmod 0700 /etc/apache2
ogs harden 2>&1 | grep -E "apache2"
ogs harden --apply --yes >/dev/null 2>&1
if [ "$(stat -c %a /etc/apache2)" != "700" ]; then
    echo "ÉCHEC : /etc/apache2 a été desserré ($(stat -c %a /etc/apache2))"
    exit 1
fi
echo "/etc/apache2 est resté en 0700"

echo
echo "--- après : ce qu'un utilisateur de projet peut voir ---"
for d in /etc/apache2 /etc/nginx /etc/mysql /etc/postgresql /etc/ogs /etc/telegraf /etc/cron.d /etc/logrotate.d; do
    [ -d "$d" ] || continue
    if su -s /bin/sh shopfr -c "ls $d" >/dev/null 2>&1; then
        echo "ÉCHEC : $d reste lisible ($(stat -c %a "$d"))"
        exit 1
    fi
    echo "  $d : fermé ($(stat -c %a "$d") $(stat -c %U:%G "$d"))"
done
if su -s /bin/sh shopfr -c 'cat /etc/telegraf/telegraf.conf' 2>/dev/null | grep -q secret; then
    echo "ÉCHEC : le jeton de métriques reste lisible"
    exit 1
fi
echo "  le jeton de métriques n'est plus lisible"

echo
echo "--- les démons gardent l'accès à leur configuration (D56) ---"
# MariaDB lit ses fichiers d'options sous mysql (User=mysql dans l'unité) et ignore
# sans un mot ceux qu'il ne peut pas ouvrir : au redémarrage suivant, il repartait
# sur ses défauts, à l'écoute de toutes les interfaces. Le serveur du scénario,
# lancé en root par mariadbd-safe avant le durcissement, ne le verrait pas : on
# éprouve la lecture elle-même, sous l'identité du service.
if [ "$(stat -c %G /etc/mysql)" != mysql ]; then
    echo "ÉCHEC : /etc/mysql n'est pas au groupe mysql ($(stat -c %U:%G /etc/mysql))"
    exit 1
fi
if ! su -s /bin/sh mysql -c '/usr/sbin/mariadbd --print-defaults' 2>/dev/null | grep -q -- '--bind-address'; then
    echo "ÉCHEC : sous mysql, MariaDB ne lit plus ses fichiers d'options"
    exit 1
fi
echo "  MariaDB, sous mysql : lit toujours bind-address"
# Les workers du serveur web ouvrent à la requête ce qu'un auth_basic_user_file ou
# un AuthUserFile désigne : fermé à www-data, le site protégé rendait une 500.
if ! su -s /bin/sh www-data -c 'cat /etc/nginx/ogs-essai.htpasswd' >/dev/null 2>&1; then
    echo "ÉCHEC : www-data ne lit plus un fichier d'authentification sous /etc/nginx ($(stat -c '%a %U:%G' /etc/nginx))"
    exit 1
fi
echo "  www-data lit toujours /etc/nginx/ogs-essai.htpasswd"
# PostgreSQL garde le propriétaire que le paquet lui donne — pg_createcluster lancé
# sous postgres y crée une version —, et relit sa configuration fermée en
# redémarrant ; « PostgreSQL : administrable », plus bas, en dépend.
if [ "$(stat -c %U /etc/postgresql)" != postgres ]; then
    echo "ÉCHEC : /etc/postgresql a été repris à postgres ($(stat -c %U:%G /etc/postgresql))"
    exit 1
fi
if ! pg_ctlcluster "$(ls /etc/postgresql | head -1)" main restart >/dev/null 2>&1; then
    echo "ÉCHEC : le cluster PostgreSQL ne redémarre plus sur sa configuration fermée"
    exit 1
fi
echo "  /etc/postgresql reste à postgres, le cluster a redémarré"

echo
echo "--- la racine des homes : traversable, plus énumérable (D60) ---"
if [ "$(stat -c %a /home)" != "711" ]; then
    echo "ÉCHEC : /home est en $(stat -c %a /home), attendu 711"
    exit 1
fi
if su -s /bin/sh shopfr -c 'ls /home' >/dev/null 2>&1; then
    echo "ÉCHEC : /home reste énumérable par un utilisateur de projet"
    exit 1
fi
echo "  ls /home : refusé"
# Mais le projet atteint son propre home, chemin connu : c'est la traversée.
if ! su -s /bin/sh shopfr -c 'cat /home/shop.fr/www/public/index.php' >/dev/null 2>&1; then
    echo "ÉCHEC : le projet n'atteint plus son propre home"
    exit 1
fi
echo "  cat /home/shop.fr/www/public/index.php : servi"
# Et le durcissement n'a pas débordé sur l'arborescence du projet, dont
# model.defaultDirs est le seul juge (0711 le home, 0710 ses répertoires).
if [ "$(stat -c %a /home/shop.fr)" != "711" ] || [ "$(stat -c %a /home/shop.fr/www)" != "710" ]; then
    echo "ÉCHEC : harden a débordé sur le projet ($(stat -c %a /home/shop.fr), $(stat -c %a /home/shop.fr/www))"
    exit 1
fi
echo "  le home du projet ($(stat -c %a /home/shop.fr)) et son www ($(stat -c %a /home/shop.fr/www)) sont intacts"

echo
echo "--- et rien n'est cassé ---"
# Le site, servi par Apache dont le maître lit la configuration en root.
reponse=$(curl -s -H 'Host: shop.fr' http://127.0.0.1/)
echo "site : $reponse"
if [[ "$reponse" != *"ini=oui"* ]]; then
    echo "ÉCHEC : le site n'est plus servi, ou PHP a perdu son php.ini"
    tail -5 /home/shop.fr/logs/apache-error.log 2>/dev/null
    exit 1
fi

# Le PHP en ligne de commande, sous l'identité du projet : c'est lui qui lit
# /etc/php, et c'est pour lui que ce répertoire reste ouvert.
ini=$(su -s /bin/bash shopfr -c "/home/shop.fr/.local/bin/php -r 'echo php_ini_loaded_file();'" 2>&1)
echo "php.ini vu par le cron : ${ini:-aucun}"
if [ -z "$ini" ] || [[ "$ini" == *"rror"* ]]; then
    echo "ÉCHEC : le PHP du projet ne lit plus son php.ini"
    exit 1
fi

# Les clients de bases, sous l'identité du projet.
motdepasse=$(ogs secrets show shopfr mysql/shopfr | tail -1)
if ! su -s /bin/bash shopfr -c "mariadb -h 127.0.0.1 -u shopfr -p'$motdepasse' shopfr -e 'SELECT 1'" >/dev/null 2>&1; then
    echo "ÉCHEC : le client MySQL du projet ne se connecte plus"
    exit 1
fi
echo "client MySQL : connecté"
if ! su - postgres -c "psql -tAc 'SELECT 1'" >/dev/null 2>&1; then
    echo "ÉCHEC : PostgreSQL n'est plus administrable"
    exit 1
fi
echo "PostgreSQL : administrable"

# Le rechargement d'Apache, qui relit sa configuration désormais fermée.
if ! systemctl reload apache2 2>&1; then
    echo "ÉCHEC : Apache ne recharge plus sa configuration"
    exit 1
fi
apache2ctl configtest 2>&1 | tail -1

# Le timer de la tâche (D140), qui relit son unité sous /etc/systemd fermé.
journal=/home/shop.fr/logs/cron-horodate.log
: > "$journal"; chown shopfr:shopfr "$journal"
systemctl daemon-reload
echo "attente de la minute suivante (jusqu'à 70 s)…"
for _ in $(seq 1 70); do [ -s "$journal" ] && break; sleep 1; done
if [ ! -s "$journal" ]; then
    echo "ÉCHEC : le timer ne déclenche plus la tâche"
    journalctl -u ogs-shopfr-cron-horodate.service --no-pager -n 10 2>/dev/null | tail -6
    exit 1
fi
echo "timer : a déclenché la tâche ($(tail -1 "$journal"))"

echo
echo "--- écrire une tâche ne rouvre pas /etc/cron.d (D116) ---"
ogs cron add shopfr rouvre --schedule "0 4 * * *" --command "/bin/true" >/dev/null
ogs apply shopfr --yes >/dev/null 2>&1 || true
[ -e /etc/systemd/system/ogs-shopfr-cron-rouvre.timer ] || { echo "ÉCHEC : la tâche n'a pas été posée — l'essai ne prouve rien"; exit 1; }
[ -z "$(ls -A /etc/cron.d | grep ogs-)" ] || { echo "ÉCHEC : ogs ne doit plus rien écrire dans /etc/cron.d (D140)"; exit 1; }
if [ "$(stat -c %a /etc/cron.d)" != 750 ]; then
    echo "ÉCHEC : /etc/cron.d rouvert en $(stat -c %a /etc/cron.d) par l'écriture d'une tâche"
    exit 1
fi
echo "  /etc/cron.d toujours en 750 après l'écriture d'une tâche"

echo
echo "--- ogs lui-même fonctionne toujours ---"
ogs harden 2>&1 | tail -2
ogs doctor 2>&1 | grep -iE "droits des répertoires"
ogs project list 2>&1 | tail -2

echo
echo "--- et l'utilisateur ne voit pas la carte du parc ---"
if su -s /bin/sh shopfr -c 'ls /etc/ogs/projects' >/dev/null 2>&1; then
    echo "ÉCHEC : les déclarations de projets sont lisibles"
    exit 1
fi
echo "  /etc/ogs/projects est hors de portée"

echo
echo "RÉSULTAT : les répertoires de configuration et la racine des homes sont fermés"
echo "           aux utilisateurs de projet, sans qu'aucun service ni ogs lui-même"
echo "           n'en souffre : le site est servi, /home reste traversable et"
echo "           l'arborescence des projets est intacte ; un répertoire déjà plus"
echo "           strict n'est pas desserré."
