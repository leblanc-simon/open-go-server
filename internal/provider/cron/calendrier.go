package cron

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"leblanc.io/open-go-server/internal/model"
)

// Ce fichier porte ce que D140 exige d'un horaire et d'une commande avant
// qu'une tâche ne devienne une paire d'unités systemd : la traduction des cinq
// champs de cron en « OnCalendar », le refus de l'heure que le changement
// d'heure fait sauter, et la citation de la commande pour « ExecStart ».

// champ décrit un champ de cron : ses bornes, et ce qu'un « * » y vaut.
type champ struct {
	nom      string
	min, max int
}

var champs = [5]champ{
	{"minute", 0, 59}, {"heure", 0, 23}, {"jour du mois", 1, 31}, {"mois", 1, 12}, {"jour de semaine", 0, 7},
}

// joursSystemd sont les jours de la semaine dans l'ordre où systemd les
// normalise, indexés par le numéro de cron (0 : dimanche).
var joursSystemd = [7]string{"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"}

// reFuseau borne un nom de fuseau à ce que porte la base tz : il est recopié
// dans une unité, où un blanc ou une fin de ligne ouvrirait une autre directive.
var reFuseau = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)

// element est un élément d'un champ, entre deux virgules.
type element struct {
	etoile bool
	lo, hi int
	pas    int
}

// analyser découpe un champ en éléments. La grammaire est celle que la
// validation admet (validate.CronExpression) et que cron applique : « * »,
// « */n », « a », « a-b », « a-b/n », et « a/n », où cron ne retient que « a ».
func analyser(c champ, texte string) ([]element, error) {
	var out []element
	for _, part := range strings.Split(texte, ",") {
		e := element{pas: 1}
		if base, pas, ok := strings.Cut(part, "/"); ok {
			n, err := strconv.Atoi(pas)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("%s %q : pas d'incrément invalide", c.nom, texte)
			}
			e.pas, part = n, base
		}
		if part == "*" {
			e.etoile, e.lo, e.hi = true, c.min, c.max
			out = append(out, e)
			continue
		}
		lo, hi, plage := strings.Cut(part, "-")
		var err error
		if e.lo, err = strconv.Atoi(lo); err != nil {
			return nil, fmt.Errorf("%s %q : valeur %q non numérique", c.nom, texte, lo)
		}
		e.hi = e.lo
		if plage {
			if e.hi, err = strconv.Atoi(hi); err != nil {
				return nil, fmt.Errorf("%s %q : valeur %q non numérique", c.nom, texte, hi)
			}
		} else {
			// « 5/15 » : cron n'en retient que 5.
			e.pas = 1
		}
		if e.lo < c.min || e.hi > c.max {
			return nil, fmt.Errorf("%s %q : hors bornes (%d à %d)", c.nom, texte, c.min, c.max)
		}
		if e.lo > e.hi {
			// cron refuse la ligne, et le fichier entier avec elle.
			return nil, fmt.Errorf("%s %q : plage inversée", c.nom, texte)
		}
		out = append(out, e)
	}
	return out, nil
}

// valeurs énumère ce que les éléments désignent.
func valeurs(elements []element) []int {
	var out []int
	for _, e := range elements {
		for v := e.lo; v <= e.hi; v += e.pas {
			if !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
	}
	slices.Sort(out)
	return out
}

// calendrier rend un champ numérique dans la syntaxe de systemd.time(7).
func calendrier(c champ, elements []element) string {
	parts := make([]string, 0, len(elements))
	for _, e := range elements {
		switch {
		case e.etoile && e.pas == 1:
			// Un « * » dans la liste couvre tout le champ.
			return "*"
		case e.etoile:
			parts = append(parts, fmt.Sprintf("%d/%d", c.min, e.pas))
		case e.lo == e.hi:
			parts = append(parts, strconv.Itoa(e.lo))
		case e.pas == 1:
			parts = append(parts, fmt.Sprintf("%d..%d", e.lo, e.hi))
		default:
			parts = append(parts, fmt.Sprintf("%d..%d/%d", e.lo, e.hi, e.pas))
		}
	}
	return strings.Join(parts, ",")
}

// jours rend le champ du jour de semaine : systemd n'y connaît que des noms, et
// aucun pas. La liste est énumérée, lundi en tête comme systemd la normalise ;
// vide quand les sept jours y sont.
func jours(elements []element) string {
	var set [7]bool
	for _, v := range valeurs(elements) {
		set[v%7] = true // 7 est dimanche, comme 0
	}
	var noms []string
	for _, j := range []int{1, 2, 3, 4, 5, 6, 0} {
		if set[j] {
			noms = append(noms, joursSystemd[j])
		}
	}
	if len(noms) == 7 {
		return ""
	}
	return strings.Join(noms, ",")
}

// OnCalendar traduit un horaire de cron en expressions « OnCalendar= », dans le
// fuseau donné (D140) ; sans fuseau, systemd prend celui de la machine.
//
// Il en rend deux quand le jour du mois et le jour de semaine sont tous deux
// restreints : cron déclenche alors si l'un OU l'autre correspond, là où une
// expression de systemd exige l'un ET l'autre. Plusieurs « OnCalendar= » d'un
// même timer s'additionnent. Un champ qui commence par « * » — « */2 »
// compris — ne compte pas pour restreint : c'est la règle de cron.
func OnCalendar(schedule, timezone string) ([]string, error) {
	if timezone != "" && !reFuseau.MatchString(timezone) {
		return nil, fmt.Errorf("fuseau horaire %q invalide (attendu un nom de la base tz, « Europe/Paris »)", timezone)
	}
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cinq champs attendus (min heure jour mois jour-semaine), %d obtenu(s)", len(fields))
	}
	var e [5][]element
	for i, f := range fields {
		var err error
		if e[i], err = analyser(champs[i], f); err != nil {
			return nil, err
		}
	}
	heure := calendrier(champs[1], e[1]) + ":" + calendrier(champs[0], e[0]) + ":00"
	mois := calendrier(champs[3], e[3])
	jourMois := calendrier(champs[2], e[2])
	semaine := jours(e[4])
	expression := func(semaine, jourMois string) string {
		s := "*-" + mois + "-" + jourMois + " " + heure
		if semaine != "" {
			s = semaine + " " + s
		}
		if timezone != "" {
			s += " " + timezone
		}
		return s
	}
	if strings.HasPrefix(fields[2], "*") || strings.HasPrefix(fields[4], "*") {
		return []string{expression(semaine, jourMois)}, nil
	}
	if semaine == "" {
		// Les sept jours nommés un à un : l'alternative couvre tout.
		return []string{expression("", "*")}, nil
	}
	return []string{expression("", jourMois), expression(semaine, "*")}, nil
}

// Timezone rend le fuseau de l'horaire d'une tâche : le sien, sinon celui de la
// machine pour ogs (« cron.timezone », Europe/Paris par défaut, D140).
func Timezone(decl model.CronJob, fallback string) string {
	if decl.Timezone != "" {
		return decl.Timezone
	}
	return fallback
}

// TimezoneProblem dit pourquoi un fuseau ne peut pas suffixer un « OnCalendar= » :
// mal formé, ou inconnu de la base tz de la machine — celle que systemd lit. Un
// fuseau qu'il ne connaît pas fait refuser le timer au chargement, et la tâche
// ne tournerait plus.
func TimezoneProblem(timezone string) error {
	// « Local » est le fuseau du processus pour Go, aucun nom pour systemd.
	if !reFuseau.MatchString(timezone) || timezone == "Local" {
		return fmt.Errorf("fuseau horaire %q invalide (attendu un nom de la base tz, « Europe/Paris »)", timezone)
	}
	if _, err := time.LoadLocation(timezone); err != nil {
		return fmt.Errorf("fuseau horaire %q inconnu de la base tz de la machine (/usr/share/zoneinfo)", timezone)
	}
	return nil
}

// fuseauxSansHeureDEte sont les noms d'UTC : aucun changement d'heure n'y fait
// sauter une échéance.
var fuseauxSansHeureDEte = []string{
	"UTC", "Etc/UTC", "Universal", "Etc/Universal", "Zulu", "Etc/Zulu", "GMT", "Etc/GMT", "UCT", "Etc/UCT",
}

// DSTProblem refuse l'horaire dont le champ heure nomme 2 — valeur, liste ou
// plage — dans un fuseau autre qu'UTC (D140). Au passage à l'heure d'été,
// systemd saute sans un mot l'échéance d'une tâche fixée entre 02:00 et 03:00,
// la suivante étant celle du lendemain. « * » et « */n » restent admis : une
// tâche périodique tombe forcément dans la fenêtre, et n'y perd qu'une
// occurrence.
func DSTProblem(schedule, timezone string) error {
	if slices.Contains(fuseauxSansHeureDEte, timezone) {
		return nil
	}
	fields := strings.Fields(schedule)
	if len(fields) != 5 {
		return nil
	}
	elements, err := analyser(champs[1], fields[1])
	if err != nil {
		return nil // l'horaire est refusé ailleurs, pour sa forme
	}
	var nommes []element
	for _, e := range elements {
		if !e.etoile {
			nommes = append(nommes, e)
		}
	}
	if !slices.Contains(valeurs(nommes), 2) {
		return nil
	}
	return fmt.Errorf("l'horaire %q fixe une exécution entre 02:00 et 03:00 (%s) : au passage à l'heure "+
		"d'été cette heure n'existe pas et la tâche serait sautée — choisir une autre heure", schedule, timezone)
}

// ExecStart rend la ligne « ExecStart= » qui passe la commande d'une tâche à
// /bin/sh, comme cron le faisait.
//
// Un « \% » y redevient « % » d'abord : dans un fichier de /etc/cron.d c'était
// l'écriture d'un « % » littéral (« date +\%F »), que cron défaisait avant le
// shell — laissée, la contre-oblique atteindrait une chaîne entre apostrophes.
func ExecStart(command string) string {
	return "/bin/sh -c " + citerSystemd(strings.ReplaceAll(command, `\%`, `%`))
}

// citerSystemd cite un argument d'une ligne de commande d'unité. systemd n'est
// pas un shell : entre guillemets il défait les échappements du C, développe
// « $VAR » et « ${VAR} », et résout « %x » avant tout le reste. Chacun est
// neutralisé — « \\ », « \" », « $$ », « %% » —, de sorte que le shell reçoive
// la commande à l'octet près. Aucun « % » ne reste spécificateur, à l'inverse de
// « Environment= » (systemdEnv, D117) : une ligne de cron n'en a jamais connu.
func citerSystemd(arg string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `$$`, `%`, `%%`).Replace(arg) + `"`
}
