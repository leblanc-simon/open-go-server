package cli

import (
	"strings"
	"testing"

	"leblanc.io/open-go-server/internal/model"
)

// Le contrôle de l'heure 2 est livré avant le passage aux timers (D140) : il
// nomme chaque tâche que le plan refusera, dans le fuseau qui sera le sien.
func TestDoctorNommeLesTachesALHeureDeux(t *testing.T) {
	proj := func(id string, crons ...model.CronJob) *model.Project {
		p := &model.Project{}
		p.Metadata.Name = id
		p.Spec.Crons = crons
		return p
	}
	type ligne struct{ status, detail string }
	run := func(fallback string, projects ...*model.Project) []ligne {
		var out []ligne
		cronScheduleChecks(fallback, projects, func(_, status, detail, _ string) {
			out = append(out, ligne{status, detail})
		})
		return out
	}

	got := run("Europe/Paris",
		proj("shopfr",
			model.CronJob{Name: "purge", Schedule: "30 2 * * *"},
			model.CronJob{Name: "stats", Schedule: "0 1-3 * * *"},
			model.CronJob{Name: "toutes", Schedule: "*/5 * * * *"},
			model.CronJob{Name: "utc", Schedule: "30 2 * * *", Timezone: "UTC"},
			model.CronJob{Name: "faux", Schedule: "0 4 * * *", Timezone: "Europe/Atlantide"}))
	var avert, echecs []string
	for _, l := range got {
		switch l.status {
		case "avertissement":
			avert = append(avert, l.detail)
		case "échec":
			echecs = append(echecs, l.detail)
		default:
			t.Errorf("ligne inattendue : %+v", l)
		}
	}
	if len(avert) != 2 || !strings.Contains(avert[0], "tâche purge") || !strings.Contains(avert[1], "tâche stats") {
		t.Errorf("avertissements : %q", avert)
	}
	if len(echecs) != 1 || !strings.Contains(echecs[0], "Europe/Atlantide") {
		t.Errorf("échecs : %q", echecs)
	}

	// En UTC pour tout le parc, l'heure 2 ne saute jamais.
	got = run("UTC", proj("shopfr", model.CronJob{Name: "purge", Schedule: "30 2 * * *"}))
	if len(got) != 1 || got[0].status != "ok" {
		t.Errorf("parc en UTC : %+v", got)
	}

	// Un cron.timezone inconnu est nommé.
	got = run("Mars/Olympus")
	if len(got) != 1 || got[0].status != "échec" || !strings.Contains(got[0].detail, "cron.timezone") {
		t.Errorf("cron.timezone inconnu : %+v", got)
	}
}
