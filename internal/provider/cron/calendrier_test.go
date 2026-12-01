package cron

import (
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"leblanc.io/open-go-server/internal/model"
)

// D140 : les cinq champs de cron se traduisent en « OnCalendar », dans le fuseau
// de la tâche.
func TestOnCalendarTraduitLesCinqChamps(t *testing.T) {
	for _, c := range []struct {
		horaire, fuseau string
		attendu         []string
	}{
		{"* * * * *", "Europe/Paris", []string{"*-*-* *:*:00 Europe/Paris"}},
		{"*/5 * * * *", "Europe/Paris", []string{"*-*-* *:0/5:00 Europe/Paris"}},
		{"0 3 * * *", "Europe/Paris", []string{"*-*-* 3:0:00 Europe/Paris"}},
		{"0 3 * * *", "", []string{"*-*-* 3:0:00"}},
		{"15,45 8-18/2 * * 1-5", "UTC", []string{"Mon,Tue,Wed,Thu,Fri *-*-* 8..18/2:15,45:00 UTC"}},
		{"0 */2 * * *", "UTC", []string{"*-*-* 0/2:0:00 UTC"}},
		{"30 4 1,15 * *", "UTC", []string{"*-*-1,15 4:30:00 UTC"}},
		{"0 0 */2 1-6 *", "UTC", []string{"*-1..6-1/2 0:0:00 UTC"}},
		// Dimanche s'écrit 0 ou 7, et systemd range lundi en tête.
		{"0 6 * * 0", "UTC", []string{"Sun *-*-* 6:0:00 UTC"}},
		{"0 6 * * 7", "UTC", []string{"Sun *-*-* 6:0:00 UTC"}},
		{"0 6 * * 5-7", "UTC", []string{"Fri,Sat,Sun *-*-* 6:0:00 UTC"}},
		// « a/n » : cron n'en retient que « a ».
		{"5/15 * * * *", "UTC", []string{"*-*-* *:5:00 UTC"}},
		// Un « * » dans une liste couvre le champ.
		{"0,* * * * *", "UTC", []string{"*-*-* *:*:00 UTC"}},
		// Jour du mois et jour de semaine tous deux restreints : l'un OU l'autre.
		{"0 0 1 * 1", "UTC", []string{"*-*-1 0:0:00 UTC", "Mon *-*-* 0:0:00 UTC"}},
		{"0 0 13 * 5", "Europe/Paris", []string{"*-*-13 0:0:00 Europe/Paris", "Fri *-*-* 0:0:00 Europe/Paris"}},
		// « */2 » commence par « * » : cron exige alors l'un ET l'autre.
		{"0 0 */2 * 1", "UTC", []string{"Mon *-*-1/2 0:0:00 UTC"}},
		{"0 0 1 * */2", "UTC", []string{"Tue,Thu,Sat,Sun *-*-1 0:0:00 UTC"}},
		// Les sept jours nommés un à un : l'alternative couvre tout.
		{"0 0 1 * 0-6", "UTC", []string{"*-*-* 0:0:00 UTC"}},
	} {
		got, err := OnCalendar(c.horaire, c.fuseau)
		if err != nil {
			t.Errorf("%q : %v", c.horaire, err)
			continue
		}
		if !slices.Equal(got, c.attendu) {
			t.Errorf("%q (%s) : %q, attendu %q", c.horaire, c.fuseau, got, c.attendu)
		}
	}
}

func TestOnCalendarRefuseCeQuIlNeSaitPasRendre(t *testing.T) {
	for _, c := range []struct{ horaire, fuseau string }{
		{"0 3 * *", "UTC"},
		{"0 3 * * * *", "UTC"},
		{"60 3 * * *", "UTC"},
		{"0 3 0 * *", "UTC"},
		{"0 20-3 * * *", "UTC"}, // plage inversée : cron refuse la ligne
		{"0 3 * * lun", "UTC"},
		{"*/0 3 * * *", "UTC"},
		{"0 3 * * *", "Europe/Paris\nOnCalendar=minutely"},
		{"0 3 * * *", "Europe Paris"},
		{"0 3 * * *", "/etc/passwd"},
	} {
		if got, err := OnCalendar(c.horaire, c.fuseau); err == nil {
			t.Errorf("%q (%q) devait être refusé, rendu %q", c.horaire, c.fuseau, got)
		}
	}
}

// D140 : un horaire qui nomme l'heure 2 est refusé hors d'UTC ; « * » et « */n »
// restent admis.
func TestDSTProblemRefuseLHeureDeux(t *testing.T) {
	for horaire, refuse := range map[string]bool{
		"30 2 * * *":     true,
		"0 1-3 * * *":    true,
		"0 0,2,4 * * *":  true,
		"0 0-22/2 * * *": true,
		"0 2/3 * * *":    true, // « 2/3 » : cron n'en retient que 2
		"0 */6,2 * * *":  true,
		"0 3 * * *":      false,
		"0 0-23/3 * * *": false, // 0, 3, 6… : jamais 2
		"*/5 * * * *":    false,
		"0 * * * *":      false,
		"0 */2 * * *":    false,
		"2 3 2 2 2":      false, // 2 partout, sauf à l'heure
	} {
		err := DSTProblem(horaire, "Europe/Paris")
		if (err != nil) != refuse {
			t.Errorf("%q à Paris : refus attendu %v, obtenu %v", horaire, refuse, err)
		}
		if err != nil && (!strings.Contains(err.Error(), "02:00") || !strings.Contains(err.Error(), "Europe/Paris")) {
			t.Errorf("le refus nomme la fenêtre et le fuseau : %v", err)
		}
		for _, utc := range []string{"UTC", "Etc/UTC"} {
			if err := DSTProblem(horaire, utc); err != nil {
				t.Errorf("%q en %s : aucun changement d'heure, aucun refus attendu : %v", horaire, utc, err)
			}
		}
	}
}

// La règle de cron pour le jour du mois et le jour de semaine vaut aussi pour
// les échéances annoncées par « ogs cron add ».
func TestNextOccurrencesJourDuMoisOuJourDeSemaine(t *testing.T) {
	depuis := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC) // un vendredi
	got, err := NextOccurrences("0 0 1 * 1", depuis, 6)
	if err != nil {
		t.Fatal(err)
	}
	var jours []string
	for _, o := range got {
		jours = append(jours, o.Format("01-02"))
	}
	// Chaque lundi, et le 1er février (un lundi lui aussi).
	if attendu := []string{"01-04", "01-11", "01-18", "01-25", "02-01", "02-08"}; !slices.Equal(jours, attendu) {
		t.Errorf("échéances %v, attendu %v", jours, attendu)
	}
	got, err = NextOccurrences("0 0 4-7/2 * *", depuis, 2)
	if err != nil || got[0].Day() != 4 || got[1].Day() != 6 {
		t.Errorf("« 4-7/2 » ne désigne que 4 et 6 : %v %v", got, err)
	}
	got, err = NextOccurrences("0 0 * * 4-7/2", depuis, 2)
	if err != nil || got[0].Weekday() != time.Saturday || got[1].Weekday() != time.Thursday {
		t.Errorf("« 4-7/2 » en jour de semaine : jeudi et samedi, jamais dimanche : %v %v", got, err)
	}
}

// Banc contre le vrai systemd : les échéances que « systemd-analyze calendar »
// tire de la traduction sont celles que l'évaluateur de cron calcule. Sauté sans
// l'outil (§16.3).
func TestOnCalendarDonneLesEcheancesDeCron(t *testing.T) {
	analyze, err := osexec.LookPath("systemd-analyze")
	if err != nil {
		t.Skip("systemd-analyze absent")
	}
	depuis := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	const n = 40
	echeances := func(expression string) ([]time.Time, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := osexec.CommandContext(ctx, analyze, "calendar", "--base-time="+depuis.Format("2006-01-02 15:04:05")+" UTC",
			"--iterations="+strconv.Itoa(n), expression)
		cmd.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C", "SYSTEMD_COLORS=0")
		out, err := cmd.CombinedOutput()
		if err != nil {
			if strings.Contains(string(out), "base-time") || strings.Contains(string(out), "unrecognized option") {
				t.Skipf("systemd-analyze sans --base-time : %s", out)
			}
			return nil, err
		}
		var got []time.Time
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			_, rest, ok := strings.Cut(line, ": ")
			if !ok || !(strings.HasPrefix(line, "Next elapse:") || strings.HasPrefix(line, "Iteration #")) {
				continue
			}
			at, err := time.Parse("Mon 2006-01-02 15:04:05 MST", strings.TrimSpace(rest))
			if err != nil {
				return nil, err
			}
			got = append(got, at.UTC())
		}
		return got, nil
	}
	for _, horaire := range []string{
		"* * * * *", "*/5 * * * *", "0 3 * * *", "15,45 8-18/2 * * 1-5", "0 */2 * * *", "30 4 1,15 * *",
		"0 0 */2 1-6 *", "0 6 * * 0", "0 6 * * 7", "0 6 * * 5-7", "5/15 * * * *", "0 0 1 * 1", "0 0 13 * 5",
		"0 0 */2 * 1", "0 0 1 * */2", "0 0 1 * 0-6", "59 23 31 * *", "0 12 28 2 *", "*/7 */5 * * *",
		"10-50/20 0-23/11 * */3 *", "0 0 * * 4-7/2", "0 0 1-7 * 1", "0 5 * 12 6,0",
	} {
		expressions, err := OnCalendar(horaire, "UTC")
		if err != nil {
			t.Errorf("%q : %v", horaire, err)
			continue
		}
		var got []time.Time
		for _, e := range expressions {
			part, err := echeances(e)
			if err != nil {
				t.Errorf("%q → %q refusé par systemd : %v", horaire, e, err)
			}
			got = append(got, part...)
		}
		slices.SortFunc(got, func(a, b time.Time) int { return a.Compare(b) })
		got = slices.CompactFunc(got, func(a, b time.Time) bool { return a.Equal(b) })
		attendu, err := NextOccurrences(horaire, depuis, n)
		if err != nil {
			t.Errorf("%q : %v", horaire, err)
			continue
		}
		// L'évaluateur ne cherche que sur un an : la comparaison s'arrête à ce
		// qu'il rend, et à ce que chaque expression a rendu de son côté.
		k := min(len(got), len(attendu), n)
		if k == 0 {
			t.Errorf("%q → %q : aucune échéance à comparer", horaire, expressions)
			continue
		}
		for i := 0; i < k; i++ {
			if !got[i].Equal(attendu[i]) {
				t.Errorf("%q → %q : échéance %d à %s sous systemd, %s sous cron", horaire, expressions, i+1,
					got[i].Format(time.RFC3339), attendu[i].Format(time.RFC3339))
				break
			}
		}
	}
}

// La commande d'une tâche atteint /bin/sh à l'octet près : systemd défait les
// échappements du C, développe « $VAR » et résout « %x » dans « ExecStart= ».
func TestExecStartCiteLaCommandePourSystemd(t *testing.T) {
	for commande, attendu := range map[string]string{
		`cd '/home/shop.fr/www' && /usr/bin/flock -n /run/ogs/shopfr/x.lock php bin/console app:x`: `/bin/sh -c "cd '/home/shop.fr/www' && /usr/bin/flock -n /run/ogs/shopfr/x.lock php bin/console app:x"`,
		`echo "$HOME" ${USER} $$`:  `/bin/sh -c "echo \"$$HOME\" $${USER} $$$$"`,
		`date +%F > a%i.log`:       `/bin/sh -c "date +%%F > a%%i.log"`,
		`date +\%F`:                `/bin/sh -c "date +%%F"`,
		`printf 'a\nb' ; echo c\\`: `/bin/sh -c "printf 'a\\nb' ; echo c\\\\"`,
	} {
		if got := ExecStart(commande); got != attendu {
			t.Errorf("%q :\n  rendu   %s\n  attendu %s", commande, got, attendu)
		}
	}
}

// Banc contre le vrai systemd : une unité du gestionnaire de l'utilisateur rend
// chaque argument cité tel que systemd le passe au programme. Sauté sans
// gestionnaire joignable (§16.3) — un conteneur, une session sans bus.
func TestSystemdRendLArgumentCiteALOctetPres(t *testing.T) {
	run := os.Getenv("XDG_RUNTIME_DIR")
	systemctl, err := osexec.LookPath("systemctl")
	if err != nil || run == "" {
		t.Skip("aucun gestionnaire systemd d'utilisateur")
	}
	if err := osexec.Command(systemctl, "--user", "show-environment").Run(); err != nil {
		t.Skip("gestionnaire systemd d'utilisateur injoignable")
	}
	printf, err := osexec.LookPath("printf")
	if err != nil {
		t.Skip("printf absent")
	}
	arguments := []string{
		`simple`,
		`deux mots  et   des blancs`,
		`echo "$HOME" ${USER} $$ $1 $`,
		`date +%F %i %% 100% %`,
		`a\nb \\ \" \' c\`,
		`'apostrophes' "guillemets" ; & | < > ( ) # ~ ! * ? [x] {y}`,
		"tabulation\tet accents éàü — «»",
		`-tiret @arobase :deux-points +plus`,
	}
	dir := filepath.Join(run, "systemd", "user")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Skip(err)
	}
	unit := "ogs-banc-" + strconv.Itoa(os.Getpid()) + ".service"
	sortie := filepath.Join(t.TempDir(), "sortie")
	var b strings.Builder
	b.WriteString("[Service]\nType=oneshot\nStandardOutput=append:" + sortie + "\n")
	for _, a := range arguments {
		// printf rend son argument suivi d'un octet nul.
		b.WriteString("ExecStart=" + printf + ` "%%s\\0" ` + citerSystemd(a) + "\n")
	}
	if err := os.WriteFile(filepath.Join(dir, unit), []byte(b.String()), 0o644); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() {
		_ = os.Remove(filepath.Join(dir, unit))
		_ = osexec.Command(systemctl, "--user", "daemon-reload").Run()
	})
	_ = osexec.Command(systemctl, "--user", "daemon-reload").Run()
	if out, err := osexec.Command(systemctl, "--user", "start", unit).CombinedOutput(); err != nil {
		t.Fatalf("démarrage de %s : %v\n%s\n%s", unit, err, out, b.String())
	}
	data, err := os.ReadFile(sortie)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	if !slices.Equal(got, arguments) {
		t.Errorf("arguments reçus :\n  %q\nattendus :\n  %q", got, arguments)
	}
}

func TestTimezoneProblem(t *testing.T) {
	for _, tz := range []string{"Europe/Paris", "UTC", "America/Argentina/Buenos_Aires", "Etc/GMT-1"} {
		if err := TimezoneProblem(tz); err != nil {
			t.Errorf("%s : %v", tz, err)
		}
	}
	// « Local » est connu de Go, inconnu de systemd ; une fin de ligne ouvrirait
	// une autre directive de l'unité.
	for _, tz := range []string{"", "Local", "Europe/Atlantide", "Europe/Paris\nUser=root", "../../etc/passwd"} {
		if TimezoneProblem(tz) == nil {
			t.Errorf("%q admis", tz)
		}
	}
	if got := Timezone(model.CronJob{}, "Europe/Paris"); got != "Europe/Paris" {
		t.Errorf("sans fuseau déclaré : %q", got)
	}
	if got := Timezone(model.CronJob{Timezone: "UTC"}, "Europe/Paris"); got != "UTC" {
		t.Errorf("fuseau déclaré : %q", got)
	}
}
