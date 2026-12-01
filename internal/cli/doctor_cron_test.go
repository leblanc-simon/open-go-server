package cli

import (
	"strings"
	"testing"

	"leblanc.io/open-go-server/internal/model"
)

// doctor nomme chaque tâche que le plan de son projet refuse (D140), dans le
// fuseau qui est le sien.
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
	var echecs []string
	for _, l := range got {
		if l.status != "échec" {
			t.Errorf("ligne inattendue : %+v", l)
		}
		echecs = append(echecs, l.detail)
	}
	if len(echecs) != 3 || !strings.Contains(echecs[0], "tâche purge") || !strings.Contains(echecs[1], "tâche stats") ||
		!strings.Contains(echecs[2], "Europe/Atlantide") {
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
