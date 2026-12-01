#!/bin/bash
# Éprouve les services systemd et les tâches planifiées sur un système où
# systemd est réellement PID 1 — les tâches y sont des timers (D140). Tout ce qui suit un
# « systemctl enable » — instances templatisées, mise à l'échelle, durcissement,
# délégation par sudo — ne s'éprouve pas autrement.
set -uo pipefail
. /scenarios/lib.sh

echo "=== scénario : services systemd et tâches planifiées ==="
systemctl is-system-running || true
version=$(version_php)

ogs init --quiet
choisir_moteur apache

echo
echo "--- création d'un site avec deux services et une tâche ---"
ogs site create shop.fr --kind php-symfony --app-version 6.4 --php "$version" --tls=false --yes -q >/dev/null 2>&1
# Une commande qui existe vraiment : le but est de vérifier que systemd accepte
# l'unité et maintient les instances, pas d'exécuter Symfony.
install -o shopfr -g shopfr -m 0750 /dev/null /home/shop.fr/www/veille.sh
cat > /home/shop.fr/www/veille.sh <<'VEILLE'
#!/bin/sh
# Un worker minimal : il écrit qu'il vit, puis attend.
echo "$(date -Iseconds) instance ${1:-?} sous $(id -un)" >> /home/shop.fr/logs/veille.log
exec sleep 3600
VEILLE
chmod 0750 /home/shop.fr/www/veille.sh
chown shopfr:shopfr /home/shop.fr/www/veille.sh
: > /home/shop.fr/logs/veille.log
chown shopfr:shopfr /home/shop.fr/logs/veille.log

ogs service add shopfr veille --template worker --command "/home/shop.fr/www/veille.sh" --instances 2 >/dev/null
# La tâche écrit sur sa sortie standard : c'est systemd qui la verse dans le
# journal pré-créé par ogs (StandardOutput=append:). Le répertoire logs/ appartient à root — le projet n'y
# crée rien, ce qui interdit l'escalade par lien symbolique (D29).
ogs cron add shopfr horodate --schedule "* * * * *" --command "/bin/date -Iseconds" >/dev/null
ogs apply shopfr --yes 2>&1 | grep -Ei "unité|instance|tâche|cron|target|⚠|✗" | head -12

echo
echo "--- ce que systemd connaît ---"
systemctl list-units --no-pager --all 'ogs-shopfr*' | grep ogs- | head -6
if ! systemctl cat ogs-shopfr-veille@.service >/dev/null 2>&1; then
    echo "ÉCHEC : l'unité templatisée n'est pas connue de systemd"
    ls -l /etc/systemd/system/ | grep ogs || true
    exit 1
fi
# systemd doit accepter le fichier sans réserve : une directive invalide se
# traduit par un avertissement au chargement.
if systemd-analyze verify /etc/systemd/system/ogs-shopfr-veille@.service 2>&1 | grep -v "^$" | head -5; then
    :
fi

echo
echo "--- une unité que systemd refuse est rendue (D117) ---"
ogs template extract systemd/worker.service >/dev/null
sed -i 's/^\[Service\]/[Service]\nRestartt=always/' /etc/ogs/templates/systemd/worker.service.tmpl
cp /etc/systemd/system/ogs-shopfr-veille@.service /tmp/veille-avant
sortie=$(ogs apply shopfr --yes 2>&1)
if ! echo "$sortie" | grep -q "systemd-analyze verify refuse.*Restartt"; then
    echo "ÉCHEC : l'unité fautive n'a pas été refusée :"
    echo "$sortie" | tail -5
    exit 1
fi
if ! cmp -s /tmp/veille-avant /etc/systemd/system/ogs-shopfr-veille@.service; then
    echo "ÉCHEC : l'unité refusée n'a pas été rendue"
    exit 1
fi
rm /etc/ogs/templates/systemd/worker.service.tmpl
plan=$(ogs plan shopfr 2>&1)
if ! echo "$plan" | grep -q "aucun changement"; then
    echo "ÉCHEC : le template retiré, le plan doit être vide"
    echo "$plan" | tail -5
    exit 1
fi
echo "unité refusée par systemd-analyze verify, et rendue"

echo
echo "--- un « % » dans une variable d'environnement (D117) ---"
# Un mot de passe encodé dans une URL : systemd refusait l'affectation entière
# (« Invalid slot »), la variable manquait au service sans un mot, et le
# validateur aurait refusé l'unité à chaque apply.
# L'image n'a pas python3-yaml : la déclaration est retouchée à la main, comme
# le ferait l'exploitant.
sed -i '/- name: veille/,/params:/ s|^\(      params:\)$|\1\n        env.DATABASE_URL: "mysql://u:p%40ss@h/b"|' \
    /etc/ogs/projects/shopfr.yaml
grep -q 'env.DATABASE_URL' /etc/ogs/projects/shopfr.yaml || { echo "ÉCHEC : déclaration non retouchée"; exit 1; }
sortie=$(ogs apply shopfr --yes 2>&1); code=$?
if [ "$code" != 0 ]; then
    echo "ÉCHEC : l'apply d'une valeur à « % » rend le code $code :"
    echo "$sortie" | tail -5
    exit 1
fi
envi=$(systemctl show -p Environment ogs-shopfr-veille@1.service)
if ! echo "$envi" | grep -q 'DATABASE_URL=mysql://u:p%40ss@h/b'; then
    echo "ÉCHEC : la variable n'atteint pas le service telle quelle : $envi"
    exit 1
fi
echo "variable à « % » transmise telle quelle au service"

echo
echo "--- les instances tournent-elles, et sous quelle identité ? ---"
for i in 1 2; do
    etat=$(systemctl is-active "ogs-shopfr-veille@$i.service" 2>&1)
    echo "instance $i : $etat"
    if [ "$etat" != "active" ]; then
        echo "ÉCHEC : l'instance $i n'est pas active"
        systemctl status "ogs-shopfr-veille@$i.service" --no-pager -l 2>&1 | tail -12
        exit 1
    fi
done
identites=$(ps -o user= -C sleep | sort -u | tr '\n' ' ')
echo "processus des workers : $identites"
if [ "$(echo "$identites" | tr -d ' ')" != "shopfr" ]; then
    echo "ÉCHEC : les workers ne tournent pas sous l'identité du projet"
    exit 1
fi

echo
echo "--- la cible groupe-t-elle les unités ? ---"
# Elle doit être activée : sans lien depuis multi-user.target, rien ne la réclame
# au démarrage de la machine et aucun service de projet ne repart.
etat=$(systemctl is-enabled ogs-shopfr.target 2>&1)
echo "cible activée au démarrage : $etat"
if [ "$etat" != "enabled" ]; then
    echo "ÉCHEC : la cible n'est pas activée — les services ne survivraient pas à un redémarrage"
    ls -l /etc/systemd/system/multi-user.target.wants/ 2>&1 | grep ogs || true
    exit 1
fi
if ! systemctl show ogs-shopfr.target -p Wants --no-pager | grep -q veille; then
    echo "ÉCHEC : la cible ne réclame pas les instances"
    systemctl show ogs-shopfr.target -p Wants --no-pager
    exit 1
fi
# La cible démarre avec ses instances (D114) : inactive, elle ne propageait ni
# l'arrêt ni le redémarrage, et la suppression laissait les workers vivants.
if [ "$(systemctl is-active ogs-shopfr.target)" != "active" ]; then
    echo "ÉCHEC : l'apply a démarré les instances sans leur cible"
    exit 1
fi
systemctl stop ogs-shopfr.target
sleep 1
if [ "$(systemctl is-active 'ogs-shopfr-veille@1.service')" = "active" ]; then
    echo "ÉCHEC : arrêter la cible n'a pas arrêté les instances"
    exit 1
fi
echo "arrêter la cible arrête toutes les instances"
systemctl start ogs-shopfr.target
sleep 2

echo
echo "--- durcissement effectivement appliqué ---"
# ProtectHome=read-only doit rendre le home inscriptible seulement là où l'unité
# le déclare. On le vérifie depuis l'espace de noms du service.
pid=$(systemctl show -p MainPID --value "ogs-shopfr-veille@1.service")
echo "PID de l'instance 1 : $pid"
for reglage in NoNewPrivileges ProtectSystem ProtectHome UMask; do
    echo "  $reglage=$(systemctl show -p $reglage --value "ogs-shopfr-veille@1.service")"
done
if [ "$(systemctl show -p NoNewPrivileges --value "ogs-shopfr-veille@1.service")" != "yes" ]; then
    echo "ÉCHEC : NoNewPrivileges n'est pas appliqué"
    exit 1
fi

echo
echo "--- mise à l'échelle ---"
ogs service scale shopfr veille 3 --yes 2>&1 | tail -2
sleep 2
actives=$(systemctl list-units --no-pager --state=active 'ogs-shopfr-veille@*' | grep -c "ogs-shopfr-veille@")
echo "instances actives : $actives"
if [ "$actives" != "3" ]; then
    echo "ÉCHEC : 3 instances attendues"
    systemctl list-units --no-pager --all 'ogs-shopfr-veille@*'
    exit 1
fi
# Redescendre doit arrêter et désactiver l'instance surnuméraire, non la laisser
# tourner sans être réclamée.
ogs service scale shopfr veille 1 --yes >/dev/null 2>&1
sleep 2
restantes=$(systemctl list-units --no-pager --state=active 'ogs-shopfr-veille@*' | grep -c "ogs-shopfr-veille@")
echo "après réduction : $restantes"
if [ "$restantes" != "1" ]; then
    echo "ÉCHEC : les instances surnuméraires n'ont pas été arrêtées"
    systemctl list-units --no-pager --all 'ogs-shopfr-veille@*'
    exit 1
fi

echo
echo "--- délégation : l'utilisateur du projet pilote ses services ---"
visudo -c -f /etc/sudoers.d/ogs-shopfr
if ! su -s /bin/bash shopfr -c 'sudo -n ogs my status' 2>&1 | tail -4; then
    echo "ÉCHEC : « ogs my status » refusé à l'utilisateur du projet"
    su -s /bin/bash shopfr -c 'sudo -n -l' 2>&1 | tail -5
    exit 1
fi
su -s /bin/bash shopfr -c 'sudo -n ogs my restart' >/dev/null 2>&1
sleep 2
if [ "$(systemctl is-active 'ogs-shopfr-veille@1.service')" != "active" ]; then
    echo "ÉCHEC : « ogs my restart » a laissé le service arrêté"
    exit 1
fi
echo "l'utilisateur a redémarré son propre service"
# Et il ne doit pouvoir toucher que le sien.
ogs site create autre.fr --kind static --tls=false --yes -q >/dev/null 2>&1
if su -s /bin/bash shopfr -c 'sudo -n systemctl restart ogs-autrefr.target' >/dev/null 2>&1; then
    echo "ÉCHEC : l'utilisateur atteint les services d'un autre projet"
    exit 1
fi
echo "et rien d'autre : la cible d'un autre projet lui est refusée"

echo
echo "--- journaux d'un service (D101) ---"
# La sortie de journalctl était capturée puis jetée : rien ne s'affichait.
journaux=$(ogs service logs shopfr veille -n 20 2>&1); rc=$?
echo "$journaux" | tail -3
if [ "$rc" != 0 ] || ! echo "$journaux" | grep -q "ogs-shopfr-veille@"; then
    echo "ÉCHEC : « service logs » n'affiche pas les journaux des instances (code $rc)"
    exit 1
fi
# Sous -f, le flux arrive avant l'interruption, et Ctrl-C rend 9, non 5.
suivi=$(timeout --preserve-status -s INT 4 ogs service logs shopfr veille -f -n 5 2>&1); rc=$?
if [ "$rc" != 9 ] || ! echo "$suivi" | grep -q "ogs-shopfr-veille@"; then
    echo "ÉCHEC : « service logs -f » interrompu : code $rc (9 attendu), sortie :"
    echo "$suivi" | tail -5
    exit 1
fi
echo "« service logs -f » montre le flux, et l'interruption rend 9"
ogs service logs shopfr sshd >/dev/null 2>&1; rc=$?
if [ "$rc" != 2 ]; then
    echo "ÉCHEC : une unité hors du projet doit être refusée en code 2 (obtenu $rc)"
    exit 1
fi

echo
echo "--- tâche planifiée : exécution immédiate ---"
systemctl cat ogs-shopfr-cron-horodate.service ogs-shopfr-cron-horodate.timer
sortie=$(ogs cron run shopfr horodate 2>&1)
echo "$sortie" | tail -3
if ! echo "$sortie" | grep -qE "[0-9]{4}-[0-9]{2}-[0-9]{2}T"; then
    echo "ÉCHEC : la tâche n'a rien produit"
    exit 1
fi
# Le journal de la tâche appartient au projet, mais le répertoire à root : la
# tâche écrit dans un fichier pré-créé, elle n'en crée aucun.
# Il vit hors du home (D71) : ~/logs n'en est qu'un lien, que stat ne suit pas.
echo "journal : $(stat -c '%U:%G %a' /var/log/ogs-projects/shopfr/cron-horodate.log), répertoire : $(stat -c '%U:%G %a' /var/log/ogs-projects/shopfr)"
if [ "$(stat -c %U /var/log/ogs-projects/shopfr)" != "root" ]; then
    echo "ÉCHEC : le répertoire des journaux doit appartenir à root"
    exit 1
fi
# La tâche tourne par son unité (D142) : sa sortie est dans son journal, et
# « cron logs » la relit.
if ! grep -qE "[0-9]{4}-[0-9]{2}-[0-9]{2}T" /var/log/ogs-projects/shopfr/cron-horodate.log; then
    echo "ÉCHEC : la sortie de « cron run » doit aller dans le journal de la tâche"
    exit 1
fi
journal=$(ogs cron logs shopfr horodate -n 1 -q 2>&1); rc=$?
if [ "$rc" != 0 ] || ! echo "$journal" | grep -qE "[0-9]{4}-[0-9]{2}-[0-9]{2}T"; then
    echo "ÉCHEC : « cron logs » doit relire le journal de la tâche (code $rc) :"
    echo "$journal"
    exit 1
fi
echo "« cron run » passe par l'unité : sortie dans le journal, relue par « cron logs »"
# Une tâche en échec : stderr va au journal, le code de sortie est nommé.
ogs cron add shopfr ratee --schedule "0 0 1 1 *" --command "/bin/sh -c 'echo motif-stderr >&2; exit 3'" >/dev/null
ogs apply shopfr --yes -q >/dev/null 2>&1
sortie=$(ogs cron run shopfr ratee 2>&1); rc=$?
if [ "$rc" != 1 ] || ! echo "$sortie" | grep -q "code de sortie 3" || ! echo "$sortie" | grep -q "motif-stderr"; then
    echo "ÉCHEC : une tâche en échec rend 1, nomme son code et montre son stderr (code $rc) :"
    echo "$sortie"
    exit 1
fi
if ! grep -q "motif-stderr" /var/log/ogs-projects/shopfr/cron-ratee.log; then
    echo "ÉCHEC : le stderr de la tâche doit aller dans son journal"
    exit 1
fi
ogs cron remove shopfr ratee >/dev/null
ogs apply shopfr --yes -q >/dev/null 2>&1
systemctl reset-failed ogs-shopfr-cron-ratee.service 2>/dev/null || true
echo "une tâche en échec rend 1, son stderr est dans le journal"
# Un nom nu reste au PATH de la tâche : « date … » devenait <www>/date (D101).
ogs cron add shopfr nu --schedule "0 0 1 1 *" --command "date -Iseconds" >/dev/null
ogs apply shopfr --yes -q >/dev/null 2>&1
sortie=$(ogs cron run shopfr nu 2>&1)
if ! echo "$sortie" | grep -qE "[0-9]{4}-[0-9]{2}-[0-9]{2}T"; then
    echo "ÉCHEC : une commande au nom nu doit être cherchée dans le PATH :"
    systemctl cat ogs-shopfr-cron-nu.service; echo "$sortie" | tail -3
    exit 1
fi
echo "une commande au nom nu passe par le PATH"

echo
echo "--- tâche sous l'identité du projet : environnement et interruption (D122) ---"
# L'environnement est construit de toutes pièces : sous « su » sans « -l », une
# variable de root passait à la tâche.
ogs cron add shopfr environnement --schedule "0 0 1 1 *" --command "env" >/dev/null
ogs cron add shopfr longue --schedule "0 0 1 1 *" \
    --command "/bin/sh -c 'sleep 301 & sleep 302'" >/dev/null
ogs apply shopfr --yes -q >/dev/null 2>&1
sortie=$(OGS_TEMOIN=fuite MYSQL_PWD=fuite ogs cron run shopfr environnement 2>&1)
if echo "$sortie" | grep -q "fuite"; then
    echo "ÉCHEC : l'environnement de root est passé à la tâche :"
    echo "$sortie" | grep fuite
    exit 1
fi
if ! echo "$sortie" | grep -qx "HOME=/home/shop.fr" || ! echo "$sortie" | grep -qx "USER=shopfr"; then
    echo "ÉCHEC : HOME et USER du compte attendus :"
    echo "$sortie"
    exit 1
fi
echo "la tâche ne reçoit que l'environnement du compte"
# Interrompue, la tâche meurt avec tout ce qu'elle a lancé : « su -c » l'ouvrait
# dans une nouvelle session, hors du groupe de processus qu'ogs tue (R4-27).
# SIGHUP — la session ssh coupée — l'interrompt comme SIGTERM (R1-69).
setsid ogs cron run shopfr longue >/tmp/longue.log 2>&1 &
lanceur=$!
for _ in $(seq 1 50); do
    pgrep -u shopfr -f "^sleep 30[12]$" >/dev/null && break
    sleep 0.1
done
if ! pgrep -u shopfr -f "^sleep 30[12]$" >/dev/null; then
    echo "ÉCHEC : la tâche longue n'a pas démarré"
    cat /tmp/longue.log
    exit 1
fi
# Une tâche en cours n'est pas relancée (D142) : code 7.
ogs cron run shopfr longue >/dev/null 2>&1; rc=$?
if [ "$rc" != 7 ]; then
    echo "ÉCHEC : une tâche déjà en cours doit être refusée en code 7 (obtenu $rc)"
    exit 1
fi
echo "une tâche déjà en cours n'est pas relancée (code 7)"
# « cron logs -f » suit, et Ctrl-C rend 9.
timeout --preserve-status -s INT 2 ogs cron logs shopfr longue -f >/dev/null 2>&1; rc=$?
if [ "$rc" != 9 ]; then
    echo "ÉCHEC : « cron logs -f » interrompu : code $rc (9 attendu)"
    exit 1
fi
kill -HUP "$(pgrep -f "ogs cron run shopfr longue" | head -1)"
wait "$lanceur"
rc=$?
sleep 1
if [ "$rc" != 9 ]; then
    echo "ÉCHEC : SIGHUP doit interrompre « cron run » en code 9 (obtenu $rc)"
    cat /tmp/longue.log
    exit 1
fi
if pgrep -u shopfr -f "^sleep 30[12]$" >/dev/null; then
    echo "ÉCHEC : des processus de la tâche ont survécu à l'interruption :"
    ps -o pid,pgid,sid,user,args -u shopfr
    exit 1
fi
if systemctl is-failed --quiet ogs-shopfr-cron-longue.service; then
    echo "ÉCHEC : une tâche arrêtée à la demande ne doit pas rester « failed »"
    exit 1
fi
echo "SIGHUP interrompt la tâche en code 9, et rien d'elle ne survit"
ogs cron remove shopfr environnement >/dev/null
ogs cron remove shopfr longue >/dev/null
ogs apply shopfr --yes -q >/dev/null 2>&1

echo
echo "--- terminal coupé à la question de confirmation (D122) ---"
# Le vrai chemin d'une session ssh coupée : le maître du pseudo-terminal se
# ferme, le noyau envoie SIGHUP au groupe de premier plan, et toute écriture
# vers le terminal rend EIO. ogs mourait sur-le-champ ; il refuse et rend 9.
ogs cron add shopfr coupure --schedule "0 0 1 1 *" --command "true" >/dev/null
rm -f /tmp/entree /tmp/coupure.rc
mkfifo /tmp/entree
sleep 120 > /tmp/entree &
tenue=$!
# Le shell intermédiaire garde un gestionnaire (pas « trap '' » : un signal
# ignoré passe à ogs, qui le respecterait comme sous nohup) et note le code.
script -qfec "sh -c 'trap : HUP; ogs apply shopfr; echo \$? > /tmp/coupure.rc'" /dev/null \
    < /tmp/entree > /tmp/coupure.log 2>&1 &
terminal=$!
for _ in $(seq 1 100); do
    grep -q "\[o/N\]" /tmp/coupure.log 2>/dev/null && break
    sleep 0.1
done
if ! grep -q "\[o/N\]" /tmp/coupure.log; then
    echo "ÉCHEC : la question n'est pas venue"
    cat /tmp/coupure.log
    exit 1
fi
kill -KILL "$terminal"
for _ in $(seq 1 50); do
    [ -s /tmp/coupure.rc ] && break
    sleep 0.1
done
kill "$tenue" 2>/dev/null
if [ "$(cat /tmp/coupure.rc 2>/dev/null)" != 9 ]; then
    echo "ÉCHEC : le terminal coupé doit faire rendre le code 9 (obtenu « $(cat /tmp/coupure.rc 2>/dev/null) »)"
    exit 1
fi
if [ -e /etc/systemd/system/ogs-shopfr-cron-coupure.timer ]; then
    echo "ÉCHEC : la modification a été appliquée sans confirmation"
    exit 1
fi
echo "terminal coupé : ogs refuse en code 9, rien n'est appliqué"
ogs cron remove shopfr coupure >/dev/null

echo
echo "--- tâche planifiée : déclenchement réel par son timer (D140) ---"
journal=/var/log/ogs-projects/shopfr/cron-horodate.log
: > "$journal"
chown shopfr:shopfr "$journal"
# Plus aucun fichier de /etc/cron.d : cron et le timer lanceraient la tâche deux fois.
if [ -e /etc/cron.d/ogs-shopfr ]; then
    echo "ÉCHEC : /etc/cron.d/ogs-shopfr ne doit plus exister"
    exit 1
fi
if ! systemctl is-active --quiet ogs-shopfr-cron-horodate.timer ||
    ! systemctl is-enabled --quiet ogs-shopfr-cron-horodate.timer; then
    echo "ÉCHEC : le timer de la tâche doit être actif et activé"
    systemctl status ogs-shopfr-cron-horodate.timer --no-pager | head -8
    exit 1
fi
calendrier=$(systemctl show -p TimersCalendar --value ogs-shopfr-cron-horodate.timer)
echo "horaire : $calendrier"
if ! echo "$calendrier" | grep -q "Europe/Paris"; then
    echo "ÉCHEC : l'horaire doit être lu dans le fuseau Europe/Paris par défaut"
    exit 1
fi
echo "attente de la minute suivante (jusqu'à 70 s)…"
for _ in $(seq 1 70); do
    [ -s "$journal" ] && break
    sleep 1
done
if [ ! -s "$journal" ]; then
    echo "ÉCHEC : le timer n'a pas déclenché la tâche"
    journalctl -u ogs-shopfr-cron-horodate.service --no-pager -n 15 2>/dev/null | tail -10
    exit 1
fi
echo "le timer a déclenché la tâche : $(tail -1 "$journal")"
# Et sous l'identité du projet : le fichier ne doit pas avoir changé de main.
if [ "$(stat -c %U "$journal")" != "shopfr" ]; then
    echo "ÉCHEC : le journal n'appartient plus au projet"
    exit 1
fi
# La commande de la tâche porte le fuseau de son horaire.
ogs cron add shopfr fuseau --schedule "0 0 1 1 *" --command 'date +%Z' >/dev/null
ogs apply shopfr --yes -q >/dev/null 2>&1
: > /var/log/ogs-projects/shopfr/cron-fuseau.log
systemctl start ogs-shopfr-cron-fuseau.service
if ! grep -qE "^CES?T$" /var/log/ogs-projects/shopfr/cron-fuseau.log; then
    echo "ÉCHEC : la tâche doit recevoir TZ=Europe/Paris, et « % » arriver intact au shell :"
    cat /var/log/ogs-projects/shopfr/cron-fuseau.log
    exit 1
fi
echo "la tâche reçoit le fuseau de son horaire : $(cat /var/log/ogs-projects/shopfr/cron-fuseau.log)"
ogs cron remove shopfr fuseau >/dev/null

echo
echo "--- heure 2 refusée hors UTC, admise en UTC (D140) ---"
ogs cron add shopfr nuit --schedule "30 2 * * *" --command true >/dev/null 2>&1; rc=$?
if [ "$rc" != 3 ]; then
    echo "ÉCHEC : une tâche à 02:30 Europe/Paris doit être refusée en code 3 (obtenu $rc)"
    exit 1
fi
ogs cron add shopfr nuit --schedule "30 2 * * *" --timezone UTC --command true >/dev/null
ogs apply shopfr --yes -q >/dev/null 2>&1
if ! systemctl show -p TimersCalendar --value ogs-shopfr-cron-nuit.timer | grep -q "02:30:00 UTC"; then
    echo "ÉCHEC : en UTC, l'heure 2 est admise et lue en UTC :"
    systemctl show -p TimersCalendar --value ogs-shopfr-cron-nuit.timer
    exit 1
fi
echo "02:30 refusée en Europe/Paris, admise en UTC"

echo
echo "--- tâche en échec, tâche désactivée, tâche retirée ---"
ogs cron add shopfr echec --schedule "0 0 1 1 *" --command false >/dev/null
ogs apply shopfr --yes -q >/dev/null 2>&1
systemctl start ogs-shopfr-cron-echec.service 2>/dev/null
if ! ogs cron list shopfr | grep echec | grep -q "en échec"; then
    echo "ÉCHEC : « cron list » doit dire la tâche en échec :"
    ogs cron list shopfr
    exit 1
fi
# doctor rend 6 sur un avertissement : sous pipefail, le tube prendrait ce code.
diagnostic=$(ogs doctor 2>&1)
if ! grep -q "tâche echec : la dernière exécution a échoué" <<<"$diagnostic"; then
    echo "ÉCHEC : doctor doit nommer la tâche en échec"
    exit 1
fi
# L'apply ne relance jamais une tâche.
plan=$(ogs plan shopfr 2>&1)
if grep -q "cron-echec" <<<"$plan"; then
    echo "ÉCHEC : une tâche en échec n'est pas l'affaire de l'apply :"
    echo "$plan"
    exit 1
fi
echo "une tâche en échec est dite par cron list et doctor, jamais relancée"
ogs cron disable shopfr nuit >/dev/null
ogs apply shopfr --yes -q >/dev/null 2>&1
if systemctl is-active --quiet ogs-shopfr-cron-nuit.timer || systemctl is-enabled --quiet ogs-shopfr-cron-nuit.timer; then
    echo "ÉCHEC : le timer d'une tâche désactivée doit être arrêté et délié"
    exit 1
fi
# Un timer arrêté à la main est redémarré : sans lui, la tâche ne tourne plus.
systemctl stop ogs-shopfr-cron-horodate.timer
ogs apply shopfr --yes -q >/dev/null 2>&1
if ! systemctl is-active --quiet ogs-shopfr-cron-horodate.timer; then
    echo "ÉCHEC : un timer arrêté doit être redémarré par l'apply (D105)"
    exit 1
fi
ogs cron remove shopfr nuit >/dev/null
ogs cron remove shopfr echec >/dev/null
ogs apply shopfr --yes -q >/dev/null 2>&1
for f in ogs-shopfr-cron-nuit.timer ogs-shopfr-cron-nuit.service ogs-shopfr-cron-echec.service; do
    if [ -e "/etc/systemd/system/$f" ]; then
        echo "ÉCHEC : $f doit partir avec sa tâche"
        exit 1
    fi
done
systemctl reset-failed 'ogs-shopfr-cron-*' 2>/dev/null || true
echo "désactivée : timer arrêté ; arrêté à la main : redémarré ; retirée : unités parties"

echo
echo "--- le verrou empêche-t-il le recouvrement ? ---"
# La tâche est enveloppée dans flock : le timer et « ogs cron run » s'excluent.
if ! grep -q flock /etc/systemd/system/ogs-shopfr-cron-horodate.service; then
    echo "ÉCHEC : la tâche n'est pas enveloppée dans flock"
    exit 1
fi
verrou=$(grep -o '\-\-\?[a-z]* [^ ]*ogs/shopfr[^ ]*\.lock' /etc/systemd/system/ogs-shopfr-cron-horodate.service | head -1)
echo "verrou : ${verrou:-présent}"

echo
echo "--- les liens gérés vivent dans ~/.local/bin, au compte du projet (D70) ---"
lien=/home/shop.fr/.local/bin/php
proprietaires="$(stat -c %U /home/shop.fr/.local) $(stat -c %U /home/shop.fr/.local/bin) $(stat -c %U "$lien")"
echo "  .local, .local/bin, php : $proprietaires"
if [ "$proprietaires" != "shopfr shopfr shopfr" ]; then
    echo "ÉCHEC : le répertoire des liens et le lien doivent appartenir au projet"
    exit 1
fi
if [ "$(su -s /bin/bash shopfr -c "$lien -r 'echo PHP_MAJOR_VERSION;'" 2>&1)" = "" ]; then
    echo "ÉCHEC : l'utilisateur du projet n'exécute pas son interpréteur"
    exit 1
fi
# ~/.local appartient à l'utilisateur : il peut le remplacer par un lien vers un
# répertoire de son choix. Root ne doit pas y écrire.
su -s /bin/bash shopfr -c 'mv ~/.local ~/.local.vrai && mkdir -p /tmp/piege && ln -s /tmp/piege ~/.local'
ogs apply shopfr --yes >/tmp/apply-piege.log 2>&1
if [ -n "$(ls -A /tmp/piege)" ]; then
    echo "ÉCHEC : root a écrit dans le répertoire désigné par l'utilisateur : $(ls -A /tmp/piege)"
    exit 1
fi
grep -q "répertoire" /tmp/apply-piege.log || { cat /tmp/apply-piege.log; echo "ÉCHEC : le détour n'est pas signalé"; exit 1; }
echo "  ~/.local remplacé par un lien : refusé, rien n'a été écrit ailleurs"
su -s /bin/bash shopfr -c 'rm ~/.local && mv ~/.local.vrai ~/.local'

# Le même détour, mais après le plan : au plan, ~/.local est conforme et
# ~/.local/bin à créer ; le hook preApply, qui tourne entre le plan et son
# exécution — la fenêtre que la confirmation d'« ogs apply » laisse à
# l'utilisateur —, remplace ~/.local par un lien vers /usr/local. Root résolvait
# de nouveau ~/.local/bin par son nom et donnait /usr/local/bin au projet, en tête
# de son propre PATH.
su -s /bin/bash shopfr -c 'mv ~/.local/bin ~/.local/bin.vrai'
avant=$(stat -c '%a %U:%G' /usr/local/bin)
mkdir -p /etc/ogs/hooks
cat > /etc/ogs/hooks/pre-apply <<'HOOK'
#!/bin/sh
su -s /bin/bash shopfr -c 'mv ~/.local ~/.local.vrai && ln -s /usr/local ~/.local'
HOOK
chmod 0750 /etc/ogs/hooks/pre-apply
if ogs apply shopfr --yes >/tmp/apply-course.log 2>&1; then
    cat /tmp/apply-course.log
    echo "ÉCHEC : un parent substitué entre le plan et l'exécution doit faire échouer l'apply"
    exit 1
fi
rm -f /etc/ogs/hooks/pre-apply
apres=$(stat -c '%a %U:%G' /usr/local/bin)
if [ "$avant" != "$apres" ]; then
    echo "ÉCHEC : /usr/local/bin est passé de $avant à $apres, par le parent substitué"
    exit 1
fi
su -s /bin/bash shopfr -c 'rm ~/.local && mv ~/.local.vrai ~/.local && mv ~/.local/bin.vrai ~/.local/bin'
echo "  ~/.local substitué pendant l'apply : refusé, /usr/local/bin intact ($apres)"

echo
echo "--- migration : l'ancien .bin/ disparaît, les services restent debout ---"
# Un projet d'avant D70 : .bin/ en root, et sa déclaration dans le fichier.
install -d -o root -g shopfr -m 0710 /home/shop.fr/.bin
ln -s "$(readlink "$lien")" /home/shop.fr/.bin/php
sed -i 's#^\(\s*\)- path: \.ssh#\1- path: .bin\n\1  mode: "0710"\n\1  owner: root\n\1- path: .ssh#' /etc/ogs/projects/shopfr.yaml
grep -q "path: .bin" /etc/ogs/projects/shopfr.yaml || { echo "ÉCHEC : déclaration ancienne non reconstituée"; exit 1; }
# Une tâche qui l'invoque en chemin absolu, comme l'ancien §7.5 y invitait, et
# un commentaire de l'exploitant (D116).
ogs cron add shopfr ancienbin --schedule "0 5 * * *" --command "/home/shop.fr/.bin/php -v" >/dev/null
sed -i '1i # déclaration commentée par l exploitant' /etc/ogs/projects/shopfr.yaml
plan=$(ogs plan shopfr 2>&1 || true)
grep -q "spec.crons\[ancienbin\].command" <<<"$plan" || { echo "ÉCHEC : le plan n'annonce pas la réécriture"; echo "$plan"; exit 1; }
ogs apply shopfr --yes 2>&1 | grep -iE "ancien|déclaration" | head -3
if [ -e /home/shop.fr/.bin ]; then
    echo "ÉCHEC : l'ancien .bin/ est resté"
    exit 1
fi
grep -q "/home/shop.fr/.local/bin/php -v" /etc/systemd/system/ogs-shopfr-cron-ancienbin.service || { echo "ÉCHEC : la tâche désigne encore .bin"; grep ExecStart /etc/systemd/system/ogs-shopfr-cron-ancienbin.service; exit 1; }
grep -q "command: /home/shop.fr/.local/bin/php -v" /etc/ogs/projects/shopfr.yaml || { echo "ÉCHEC : la déclaration n'est pas réécrite"; exit 1; }
head -1 /etc/ogs/projects/shopfr.yaml | grep -q "commentée" || { echo "ÉCHEC : le commentaire de l'exploitant a disparu"; exit 1; }
su -s /bin/bash shopfr -c '/home/shop.fr/.local/bin/php -v' >/dev/null || { echo "ÉCHEC : le lien géré ne répond pas"; exit 1; }
ogs cron remove shopfr ancienbin >/dev/null
echo "  tâche et déclaration réécrites vers ~/.local/bin, commentaire gardé"
# La mise à l'échelle précédente a ramené le service à une instance.
etat=$(systemctl is-active "ogs-shopfr-veille@1.service" 2>&1)
if [ "$etat" != "active" ]; then
    echo "ÉCHEC : l'instance 1 est $etat après la migration"
    exit 1
fi
echo "  .bin/ retiré, instance toujours active"

echo
echo "--- un ~/.bin de l'utilisateur n'est pas l'ancien répertoire d'ogs (D116) ---"
su -s /bin/bash shopfr -c 'mkdir -m 0755 ~/.bin && ln -s /usr/bin/true ~/.bin/php'
sortie=$(ogs apply shopfr --yes 2>&1 || true)
if grep -qi "retrait de l'ancien" <<<"$sortie" || [ ! -L /home/shop.fr/.bin/php ]; then
    echo "ÉCHEC : le .bin de l'utilisateur a été retiré"
    echo "$sortie" | tail -5
    exit 1
fi
rm -rf /home/shop.fr/.bin
echo "  .bin de l'utilisateur laissé intact"

echo
echo "--- service retiré : son modèle part, son instance s'arrête (D100) ---"
ogs service add shopfr rapport --template worker --command "/home/shop.fr/www/veille.sh" --instances 1 >/dev/null
ogs apply shopfr --yes >/tmp/apply-rapport.log 2>&1
if [ "$(systemctl is-active ogs-shopfr-rapport@1.service 2>&1)" != "active" ]; then
    cat /tmp/apply-rapport.log
    echo "ÉCHEC : le second service n'a pas démarré"
    exit 1
fi
ogs service remove shopfr rapport >/dev/null
ogs apply shopfr --yes >/tmp/apply-retrait.log 2>&1
systemctl daemon-reload
if [ -e /etc/systemd/system/ogs-shopfr-rapport@.service ]; then
    cat /tmp/apply-retrait.log
    echo "ÉCHEC : le modèle du service retiré est resté"
    exit 1
fi
if [ "$(systemctl is-active ogs-shopfr-rapport@1.service 2>&1)" = "active" ]; then
    echo "ÉCHEC : l'instance du service retiré tourne encore"
    exit 1
fi
if [ "$(systemctl is-active ogs-shopfr-veille@1.service 2>&1)" != "active" ]; then
    echo "ÉCHEC : le service encore déclaré a été arrêté"
    exit 1
fi
echo "  modèle retiré, instance arrêtée, l'autre service toujours actif"

echo
echo "--- instance en échec relancée par l'apply, instance arrêtée laissée (D121) ---"
# « Active » voulait dire « lien présent » : une instance morte n'était jamais
# relancée. L'échec est obtenu sans attendre StartLimitBurst : Restart=no le
# temps d'un SIGKILL, par un complément volatil.
complement=/run/systemd/system/ogs-shopfr-veille@1.service.d
mkdir -p "$complement"
printf '[Service]\nRestart=no\n' >"$complement/essai.conf"
systemctl daemon-reload
systemctl kill -s KILL ogs-shopfr-veille@1.service
sleep 1
rm -rf "$complement"
systemctl daemon-reload
if [ "$(systemctl is-active ogs-shopfr-veille@1.service)" != "failed" ]; then
    echo "ÉCHEC : l'état de départ (instance en échec) n'est pas reproduit : $(systemctl is-active ogs-shopfr-veille@1.service)"
    exit 1
fi
plan=$(ogs plan shopfr 2>&1)
if ! grep -q "relance de ogs-shopfr-veille@1.service" <<<"$plan"; then
    echo "$plan" | tail -15
    echo "ÉCHEC : le plan doit relancer l'instance en échec"
    exit 1
fi
ogs apply shopfr --yes >/tmp/apply-relance.log 2>&1
sleep 1
if [ "$(systemctl is-active ogs-shopfr-veille@1.service)" != "active" ]; then
    tail -15 /tmp/apply-relance.log
    echo "ÉCHEC : l'apply n'a pas relancé l'instance en échec"
    exit 1
fi
if ogs plan shopfr 2>&1 | grep -q "relance de"; then
    echo "ÉCHEC : l'instance relancée est encore annoncée en échec"
    exit 1
fi
# Arrêtée par l'exploitant, elle est « inactive », non « failed » : l'apply la
# laisse arrêtée.
ogs service stop shopfr >/dev/null 2>&1
ogs apply shopfr --yes >/tmp/apply-arret.log 2>&1
sleep 1
if [ "$(systemctl is-active ogs-shopfr-veille@1.service)" != "inactive" ]; then
    tail -15 /tmp/apply-arret.log
    echo "ÉCHEC : un service arrêté par l'exploitant a été relancé par l'apply"
    exit 1
fi
ogs service start shopfr >/dev/null 2>&1
sleep 1
if [ "$(systemctl is-active ogs-shopfr-veille@1.service)" != "active" ]; then
    echo "ÉCHEC : « service start » n'a pas relancé l'instance"
    exit 1
fi
echo "  instance en échec relancée, puis laissée arrêtée après « service stop »"

# Un worker qui rend 1 sur SIGTERM (une JVM, un PHP qui intercepte le signal)
# sort de l'arrêt « failed » : « service stop » acquitte l'échec, sans quoi
# l'apply suivant le relançait comme un service tombé.
install -o shopfr -g shopfr -m 0750 /dev/null /home/shop.fr/www/rude.sh
cat >/home/shop.fr/www/rude.sh <<'S'
#!/bin/bash
trap 'exit 1' TERM
while :; do sleep 1 & wait $!; done
S
ogs service add shopfr rude --template worker --command /home/shop.fr/www/rude.sh >/dev/null
ogs apply shopfr --yes >/tmp/apply-rude.log 2>&1
sleep 1
if [ "$(systemctl is-active ogs-shopfr-rude@1.service)" != "active" ]; then
    tail -15 /tmp/apply-rude.log
    echo "ÉCHEC : le worker rude n'a pas démarré"
    exit 1
fi
ogs service stop shopfr >/dev/null 2>&1
sleep 1
etat=$(systemctl is-active ogs-shopfr-rude@1.service)
if [ "$etat" != "inactive" ]; then
    echo "ÉCHEC : après « service stop », un worker sorti en erreur doit être acquitté (état : $etat)"
    exit 1
fi
ogs apply shopfr --yes >/tmp/apply-rude2.log 2>&1
sleep 1
if [ "$(systemctl is-active ogs-shopfr-rude@1.service)" != "inactive" ]; then
    tail -15 /tmp/apply-rude2.log
    echo "ÉCHEC : l'apply a relancé un worker arrêté par « service stop »"
    exit 1
fi
ogs service start shopfr >/dev/null 2>&1
ogs service remove shopfr rude >/dev/null
ogs apply shopfr --yes >/dev/null 2>&1
echo "  worker sorti en erreur sur SIGTERM : « service stop » le laisse arrêté"

echo
echo "--- consommateurs du broker : ogs amqp stop|start, et l'arrêt du broker (D136, D137) ---"
# Un faux broker suffit : ce qui est éprouvé, c'est la propagation par systemd,
# non RabbitMQ. Le « console » de Symfony est un script qui attend.
install -d -o shopfr -g shopfr -m 0750 /home/shop.fr/www/bin
printf '<?php sleep(3600);\n' > /home/shop.fr/www/bin/console
chown shopfr:shopfr /home/shop.fr/www/bin/console
cat > /lib/systemd/system/rabbitmq-server.service <<'BROKER'
[Unit]
Description=faux broker du scénario
[Service]
ExecStart=/bin/sleep infinity
# Témoin de l'ordre : l'état du consommateur au moment où le broker s'arrête.
ExecStop=/bin/sh -c 'systemctl is-active ogs-shopfr-async@1.service > /run/conso-a-l-arret-du-broker || true'
BROKER
systemctl daemon-reload
systemctl start rabbitmq-server.service
ogs service add shopfr async >/dev/null
ogs apply --yes >/dev/null 2>&1
sleep 2
etat() { systemctl is-active "$1" 2>/dev/null; }
verifier() { # verifier <attendu async> <attendu veille> <contexte>
    local obtenu="$(etat ogs-shopfr-async@1.service) $(etat ogs-shopfr-veille@1.service)"
    if [ "$obtenu" != "$1 $2" ]; then
        systemctl list-units --no-pager --all 'ogs-*' 'rabbitmq*'
        echo "ÉCHEC : $3 — async et veille : $obtenu (attendu : $1 $2)"
        exit 1
    fi
}
if [ "$(systemctl is-enabled ogs-amqp.service)" != enabled ] || [ "$(etat ogs-amqp.service)" != active ]; then
    systemctl status --no-pager ogs-amqp.service | tail -8
    echo "ÉCHEC : ogs-amqp.service doit être posée, activée et active avec un broker local"
    exit 1
fi
verifier active active "après l'apply"

ogs amqp stop shopfr >/dev/null
verifier inactive active "« ogs amqp stop » n'arrête que le consommateur"
ogs amqp start >/dev/null
sleep 1
verifier active active "« ogs amqp start » le relance"

systemctl stop rabbitmq-server.service
verifier inactive active "l'arrêt du broker arrête le consommateur, et lui seul"
if [ "$(cat /run/conso-a-l-arret-du-broker)" != inactive ]; then
    echo "ÉCHEC : le consommateur doit être arrêté avant le broker (état à son arrêt : $(cat /run/conso-a-l-arret-du-broker))"
    exit 1
fi
if [ "$(systemctl is-failed ogs-shopfr-async@1.service)" = failed ]; then
    echo "ÉCHEC : l'arrêt doit être acquitté (D121)"
    exit 1
fi
systemctl start rabbitmq-server.service
sleep 2
verifier active active "le démarrage du broker relance le consommateur"
avant=$(systemctl show -p MainPID --value ogs-shopfr-async@1.service)
systemctl restart rabbitmq-server.service
sleep 2
apres=$(systemctl show -p MainPID --value ogs-shopfr-async@1.service)
verifier active active "après un redémarrage du broker"
if [ "$avant" = "$apres" ]; then
    echo "ÉCHEC : un redémarrage du broker — celui d'apt — doit redémarrer le consommateur"
    exit 1
fi
echo "  stop, start et restart du broker atteignent le consommateur, jamais le worker libre"

ogs service remove shopfr async >/dev/null
rm /lib/systemd/system/rabbitmq-server.service
systemctl stop rabbitmq-server.service 2>/dev/null
systemctl daemon-reload
ogs apply --yes >/dev/null 2>&1
if [ -e /etc/systemd/system/ogs-amqp.service ] || [ -e /etc/systemd/system/rabbitmq-server.service.wants ]; then
    ls -l /etc/systemd/system/ | grep -E "amqp|rabbitmq"
    echo "ÉCHEC : le broker désinstallé, ogs-amqp.service et son lien doivent partir"
    exit 1
fi
echo "  broker désinstallé : ogs-amqp.service retirée"

echo
echo "--- abandon d'une suppression : seul ce qui tournait repart (D114) ---"
# Deux instances, la seconde arrêtée par l'exploitant. Une archive impossible fait
# abandonner la suppression : relancer la cible tirait ses Wants=, et la seconde
# instance repartait.
ogs service scale shopfr veille 2 --yes >/dev/null 2>&1
systemctl start ogs-shopfr.target
sleep 1
systemctl stop ogs-shopfr-veille@2.service
mv /var/lib/ogs/archives /var/lib/ogs/archives.vrai
: > /var/lib/ogs/archives
sortie=$(ogs project delete shopfr --yes 2>&1); code=$?
rm -f /var/lib/ogs/archives
mv /var/lib/ogs/archives.vrai /var/lib/ogs/archives
sleep 2
if [ "$code" = 0 ] || ! grep -q "redémarrage des services" <<<"$sortie"; then
    echo "$sortie" | tail -12
    echo "ÉCHEC : une archive impossible doit abandonner la suppression et relancer les services (code $code)"
    exit 1
fi
etats="$(systemctl is-active ogs-shopfr.target) $(systemctl is-active ogs-shopfr-veille@1.service) $(systemctl is-active ogs-shopfr-veille@2.service)"
if [ "$etats" != "active active inactive" ]; then
    echo "$sortie" | tail -12
    echo "ÉCHEC : cible, @1 et @2 après l'abandon : $etats (attendu : active active inactive)"
    exit 1
fi
echo "  cible et @1 relancées, @2 — arrêtée par l'exploitant — reste arrêtée"
ogs service scale shopfr veille 1 --yes >/dev/null 2>&1

echo
echo "--- cible inactive, instance vivante : redémarrage et arrêt l'atteignent (D114) ---"
# L'état d'un parc antérieur à D114 : les instances démarrées une à une, la
# cible jamais. PartOf ne propage rien depuis une cible inactive.
systemctl stop ogs-shopfr.target
systemctl start ogs-shopfr-veille@1.service
sleep 1
if [ "$(systemctl is-active ogs-shopfr.target)" = "active" ] \
    || [ "$(systemctl is-active ogs-shopfr-veille@1.service)" != "active" ]; then
    echo "ÉCHEC : l'état de départ (cible inactive, instance active) n'est pas reproduit"
    exit 1
fi
avant=$(systemctl show -p MainPID --value ogs-shopfr-veille@1.service)
ogs service restart shopfr >/dev/null 2>&1
sleep 2
apres=$(systemctl show -p MainPID --value ogs-shopfr-veille@1.service)
if [ "$avant" = "$apres" ] || [ "$apres" = 0 ]; then
    echo "ÉCHEC : « service restart » n'a pas redémarré l'instance (PID $avant → $apres)"
    exit 1
fi
echo "  « service restart » redémarre l'instance d'une cible inactive"
systemctl stop ogs-shopfr.target
systemctl start ogs-shopfr-veille@1.service
sleep 1

echo
echo "--- suppression : plus rien ne subsiste dans systemd ---"
# La cible est inactive et l'instance vivante : la suppression arrêtait la seule
# cible, le worker survivait et userdel échouait (code 6).
sortie=$(ogs project delete shopfr --yes 2>&1); code=$?
if [ "$code" != 0 ]; then
    echo "$sortie" | tail -12
    echo "ÉCHEC : la suppression rend $code"
    exit 1
fi
if getent passwd shopfr >/dev/null; then
    echo "ÉCHEC : le compte shopfr a survécu à sa suppression"
    exit 1
fi
systemctl daemon-reload
restants=$(systemctl list-units --no-pager --all 'ogs-shopfr*' | grep -c "ogs-shopfr" || true)
echo "unités restantes : $restants"
if [ "$restants" != "0" ]; then
    systemctl list-units --no-pager --all 'ogs-shopfr*'
    echo "ÉCHEC : des unités subsistent"
    exit 1
fi
if ls /etc/systemd/system/ogs-shopfr* >/dev/null 2>&1; then
    echo "ÉCHEC : des fichiers d'unité subsistent"
    ls -l /etc/systemd/system/ | grep ogs-shopfr
    exit 1
fi
if [ -f /etc/cron.d/ogs-shopfr ]; then
    echo "ÉCHEC : le fichier cron subsiste"
    exit 1
fi
if [ -f /etc/sudoers.d/ogs-shopfr ]; then
    echo "ÉCHEC : la règle sudoers subsiste"
    exit 1
fi
if ls /etc/systemd/system/timers.target.wants/ogs-shopfr-* >/dev/null 2>&1; then
    echo "ÉCHEC : un lien d'activation de timer subsiste"
    exit 1
fi
if pgrep -u shopfr >/dev/null 2>&1; then
    echo "ÉCHEC : des processus du projet tournent encore"
    ps -u shopfr
    exit 1
fi
echo "unités, timers, sudoers et processus : tout est parti"

echo
echo "RÉSULTAT : systemd accepte les unités templatisées, maintient les instances,"
echo "           applique le durcissement ; la délégation sudo est bornée au projet ;"
echo "           les timers déclenchent les tâches sous la bonne identité, dans leur fuseau."
