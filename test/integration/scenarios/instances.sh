#!/bin/bash
# Éprouve les projets multi-instances (D143) en root, sous un vrai systemd, avec
# un vrai MariaDB et les deux moteurs web.
#
# Ce que les tests unitaires ne peuvent pas voir — le mode préfixé n'exécute ni
# FPM, ni systemd, ni le moteur de base :
#   — le maître FPM lit, en root, le fichier 0600 que le pool inclut, et ses
#     env[] n'atteignent que le pool de leur instance : chaque domaine répond
#     avec ses propres variables, sous Apache comme sous nginx ;
#   — systemd lit l'EnvironmentFile 0600 de la tâche avant de changer
#     d'identité : la tâche de chaque instance tourne sous ses variables ;
#   — chaque instance a sa base, et la DATABASE_URL de son fichier s'y connecte ;
#   — une instance ajoutée est servie au premier apply, une instance retirée
#     emporte vhost, pool, unités et fichiers, sans toucher aux autres ;
#   — la suppression du projet retire tout, fichiers de variables compris.
set -uo pipefail
. /scenarios/lib.sh

echec() { echo "ÉCHEC : $*"; exit 1; }
regime() { stat -c '%U:%G %a' "$1" 2>/dev/null; }
# sert vérifie que host rend contenu sur le port 80, en laissant à un
# rechargement le temps d'aboutir.
sert() {
    local host=$1 chemin=$2 contenu=$3 obtenu=""
    for _ in $(seq 1 10); do
        obtenu=$(curl -s -H "Host: $host" "http://127.0.0.1$chemin")
        [ "$obtenu" = "$contenu" ] && return 0
        sleep 1
    done
    echo "  $host$chemin a rendu : $(head -c 300 <<<"$obtenu")"
    return 1
}
# Une sonde écrite une fois pour toutes (opcache, revalidate_freq=2), en contrôleur
# frontal, appelée par une URL virtuelle — le vhost nginx de Symfony n'exécute que
# lui (D119) : elle rend
# l'instance, le cache et un fragment de la base, tels que le pool les reçoit.
poser_sonde() {
    local public=/home/app.test/www/public
    mkdir -p "$public"
    cat >"$public/index.php" <<'PHP'
<?php
$u = parse_url((string) getenv('DATABASE_URL'));
echo getenv('OGS_INSTANCE'), '|', getenv('APP_CACHE_DIR'), '|', ltrim($u['path'] ?? '', '/'), '|', getenv('CABINET');
PHP
    chown -R jurist:jurist /home/app.test/www/public
}
attendu() {
    local i=$1 base=$2 cabinet=$3
    echo "$i|/home/app.test/www/var/instances/$i/cache|$base|$cabinet"
}
# base_de lit, dans le fichier systemd d'une instance, la DATABASE_URL et s'y
# connecte sous le compte qu'elle nomme.
connexion() {
    local i=$1 url
    url=$(sed -n 's/^DATABASE_URL=//p' "/etc/ogs/env/jurist.$i.env" | sed "s/^['\"]//; s/['\"]$//")
    [ -n "$url" ] || return 1
    URL="$url" python3 - <<'PY'
import os, subprocess, sys, urllib.parse
u = urllib.parse.urlsplit(os.environ["URL"])
r = subprocess.run(["mariadb", "-u", urllib.parse.unquote(u.username), "-N", "-e", "SELECT DATABASE()",
                    u.path.lstrip("/")], env={**os.environ, "MYSQL_PWD": urllib.parse.unquote(u.password)},
                   capture_output=True, text=True)
sys.stdout.write(r.stdout.strip())
sys.exit(r.returncode)
PY
}

echo "=== scénario : projets multi-instances ==="
version=$(version_php)
systemctl start mariadb >/dev/null 2>&1
for _ in $(seq 1 30); do
    mariadb -e 'SELECT 1' >/dev/null 2>&1 && break
    sleep 1
done
mariadb -e 'SELECT 1' >/dev/null 2>&1 || echec "MariaDB n'a pas démarré"
systemctl start "php$version-fpm" >/dev/null 2>&1
ogs init --quiet
choisir_moteur apache

echo
echo "--- un code, deux instances, sous Apache ---"
sortie=$(ogs site create app.test --kind php-symfony --app-version 6.4 --php "$version" --id jurist \
    --db mysql --cron "* * * * *:/usr/bin/env" --tls=false \
    --instance un=un.test,www.un.test --instance deux=deux.test --yes 2>&1) ||
    { echo "$sortie" | tail -12; echec "création du projet multi-instances"; }
for i in un deux; do
    for f in "/etc/ogs/env/jurist.$i.env" "/etc/ogs/env/jurist.$i.fpm.conf"; do
        [ "$(regime "$f")" = "root:root 600" ] || echec "$f : $(regime "$f"), attendu root:root 600"
    done
    grep -qF "include = /etc/ogs/env/jurist.$i.fpm.conf" "/etc/php/$version/fpm/pool.d/jurist_$i.conf" ||
        echec "le pool de $i n'inclut pas ses variables"
done
if grep -rqs "DATABASE_URL" /etc/apache2/sites-available/ /etc/php/"$version"/fpm/pool.d/ /etc/systemd/system/; then
    echec "une DATABASE_URL figure dans un fichier lisible de tous"
fi
echo "variables en 0600 sous /etc/ogs/env, incluses par chaque pool ; aucune ailleurs"

# Une variable propre à chaque instance, par la déclaration.
python3 - <<'PY'
chemin = "/etc/ogs/projects/jurist.yaml"
s = open(chemin).read()
for nom, cabinet in (("un", "Cabinet Un"), ("deux", "Cabinet Deux")):
    ligne = "    - name: %s\n" % nom
    assert ligne in s, ligne
    s = s.replace(ligne, ligne + "      env:\n        CABINET: %s\n" % cabinet, 1)
open(chemin, "w").write(s)
PY
sortie=$(ogs apply jurist --yes 2>&1) || { echo "$sortie" | tail -12; echec "apply après ajout des variables"; }
poser_sonde
sert un.test /sonde "$(attendu un jurist_un 'Cabinet Un')" || echec "un.test ne reçoit pas ses variables"
sert www.un.test /sonde "$(attendu un jurist_un 'Cabinet Un')" || echec "www.un.test ne reçoit pas ses variables"
sert deux.test /sonde "$(attendu deux jurist_deux 'Cabinet Deux')" || echec "deux.test ne reçoit pas ses variables"
echo "chaque domaine reçoit, par son pool, ses propres variables"

echo
echo "--- chaque instance a sa base, et sa DATABASE_URL s'y connecte ---"
for i in un deux; do
    base=$(connexion "$i") || echec "la DATABASE_URL de $i ne se connecte pas"
    [ "$base" = "jurist_$i" ] || echec "la DATABASE_URL de $i désigne $base"
done
if mariadb -N -e "SHOW DATABASES" | grep -qx jurist; then
    echec "une base commune jurist a été créée"
fi
echo "jurist_un et jurist_deux, une par instance"

echo
echo "--- les tâches tournent par instance, sous leurs variables ---"
for i in un deux; do
    systemctl cat "ogs-jurist-cron-env-$i.service" | grep -qF "EnvironmentFile=/etc/ogs/env/jurist.$i.env" ||
        echec "l'unité de la tâche de $i ne lit pas ses variables"
    sortie=$(ogs cron run jurist "env-$i" 2>&1) || { echo "$sortie" | tail -5; echec "cron run env-$i"; }
    journal=$(ogs cron logs jurist "env-$i" -n 50 -q 2>&1)
    grep -qx "OGS_INSTANCE=$i" <<<"$journal" || { echo "$journal" | tail -5; echec "la tâche de $i ne voit pas OGS_INSTANCE"; }
    grep -q "^DATABASE_URL=mysql://jurist_$i:" <<<"$journal" || echec "la tâche de $i ne voit pas sa base"
    grep -qx "CABINET=Cabinet ${i^}" <<<"$journal" || echec "la tâche de $i ne voit pas sa variable déclarée"
done
echo "env-un et env-deux tournent chacune sous les variables de leur instance"

echo
echo "--- second plan : rien à faire ---"
plan=$(ogs plan jurist 2>&1)
if grep -qE "^\s*[+~] variables de l'instance" <<<"$plan"; then
    echo "$plan" | tail -20
    echec "les fichiers de variables changent au second plan"
fi

echo
echo "--- une instance ajoutée, puis retirée ---"
ogs instance add jurist trois trois.test --env CABINET=Trois >/dev/null 2>&1 || echec "instance add"
sortie=$(ogs apply jurist --yes 2>&1) || { echo "$sortie" | tail -12; echec "apply après instance add"; }
sert trois.test /sonde "$(attendu trois jurist_trois Trois)" || echec "trois.test n'est pas servi"
sert un.test /sonde "$(attendu un jurist_un 'Cabinet Un')" || echec "un.test a changé avec l'ajout de trois"
ogs instance remove jurist trois >/dev/null 2>&1 || echec "instance remove"
sortie=$(ogs apply jurist --yes 2>&1) || { echo "$sortie" | tail -12; echec "apply après instance remove"; }
for f in /etc/ogs/env/jurist.trois.env /etc/ogs/env/jurist.trois.fpm.conf \
    "/etc/php/$version/fpm/pool.d/jurist_trois.conf" /etc/apache2/sites-enabled/jurist_trois.conf \
    /etc/systemd/system/ogs-jurist-cron-env-trois.service /etc/systemd/system/ogs-jurist-cron-env-trois.timer; do
    [ -e "$f" ] && echec "$f a survécu au retrait de l'instance"
done
mariadb -N -e "SHOW DATABASES" | grep -qx jurist_trois || echec "la base d'une instance retirée doit rester"
sert deux.test /sonde "$(attendu deux jurist_deux 'Cabinet Deux')" || echec "deux.test ne répond plus"
echo "trois est servie à l'ajout ; son retrait emporte tout sauf sa base"
mariadb -e "DROP DATABASE jurist_trois; DROP USER IF EXISTS 'jurist_trois'@'localhost'"

echo
echo "--- sous nginx ---"
choisir_moteur nginx
sortie=$(ogs apply jurist --yes 2>&1) || { echo "$sortie" | tail -12; echec "apply sous nginx"; }
sert un.test /sonde "$(attendu un jurist_un 'Cabinet Un')" || echec "nginx : un.test ne reçoit pas ses variables"
sert deux.test /sonde "$(attendu deux jurist_deux 'Cabinet Deux')" || echec "nginx : deux.test ne reçoit pas ses variables"
echo "nginx sert chaque instance par son pool"

echo
echo "--- suppression ---"
sortie=$(ogs project delete jurist --no-dump --yes 2>&1); code=$?
[ "$code" -eq 0 ] || { echo "$sortie" | tail -10; echec "suppression : code $code"; }
restes=$(ls /etc/ogs/env/jurist.* "/etc/php/$version/fpm/pool.d/jurist_"* /etc/systemd/system/ogs-jurist-* 2>/dev/null)
[ -z "$restes" ] || echec "restes après suppression : $restes"
echo "la suppression retire pools, unités et fichiers de variables"

echo
echo "RÉSULTAT : chaque instance reçoit ses variables par son pool (Apache et nginx) et par l'EnvironmentFile de ses tâches, fichiers en 0600 ; elle a sa base, s'ajoute et se retire sans toucher aux autres."
exit 0
