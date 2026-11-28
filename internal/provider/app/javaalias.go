package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// DefaultJavaDistribution est la distribution d'un alias Java qui n'en nomme
// aucune : Temurin, la construction d'OpenJDK de la fondation Eclipse (D139).
const DefaultJavaDistribution = "tem"

// SDKMANAPI est la racine de l'API publique de SDKMAN.
const SDKMANAPI = "https://api.sdkman.io/2"

// graalFamily nomme les distributions numérotées d'après GraalVM, non d'après
// Java : « 25.6.5.1-graal » côtoie « 25.0.5.1-graal », « 23.1.0.0-mandrel » sert
// Java 21. Une majeure n'y désigne pas une version de Java : l'alias est refusé,
// l'identifiant complet exigé (D139).
var graalFamily = map[string]bool{"graal": true, "graalce": true, "mandrel": true, "nik": true}

// reJavaAlias reconnaît un alias : une majeure, et une distribution facultative.
// Un identifiant de SDKMAN porte toujours un point ; un alias jamais.
var reJavaAlias = regexp.MustCompile(`^([0-9]{1,3})(?:-([a-z]+))?$`)

// JavaAlias est une version Java désignée par sa majeure (D139).
type JavaAlias struct {
	Major        int
	Distribution string
}

func (a JavaAlias) String() string { return fmt.Sprintf("%d-%s", a.Major, a.Distribution) }

// ErrJavaAlias marque un alias refusé ou sans version publiée : une faute de
// la demande, que distingue l'injoignabilité de l'API.
var ErrJavaAlias = errors.New("alias de version Java")

// ParseJavaAlias dit si version est un alias (« 21 », « 21-tem ») et le
// décompose. Un identifiant complet rend ok faux, sans erreur. Une distribution
// de la famille GraalVM est refusée.
func ParseJavaAlias(version string) (alias JavaAlias, ok bool, err error) {
	m := reJavaAlias.FindStringSubmatch(version)
	if m == nil {
		return JavaAlias{}, false, nil
	}
	major, _ := strconv.Atoi(m[1])
	dist := m[2]
	if dist == "" {
		dist = DefaultJavaDistribution
	}
	if graalFamily[dist] {
		return JavaAlias{}, true, fmt.Errorf("%w %q : la distribution %s est numérotée d'après GraalVM, "+
			"non d'après Java — donner l'identifiant complet de SDKMAN (« sdk list java »)", ErrJavaAlias, version, dist)
	}
	return JavaAlias{Major: major, Distribution: dist}, true, nil
}

// reJavaIdentifier décompose un identifiant ordinaire de SDKMAN : version
// numérique, build facultatif, distribution. Les variantes (« -fx », « -crac »),
// les préversions (« +ea.25 ») et les numérotations à lettres n'y entrent pas :
// elles se demandent par leur identifiant complet.
var reJavaIdentifier = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)*)(?:\+([0-9]+(?:\.[0-9]+)*))?-([a-z]+)$`)

// Pick retient, parmi les identifiants publiés, le plus récent de la majeure et
// de la distribution de l'alias.
func (a JavaAlias) Pick(identifiers []string) (string, error) {
	var (
		best             string
		bestVer, bestBld []int
		distributions    = map[string]bool{}
	)
	for _, id := range identifiers {
		m := reJavaIdentifier.FindStringSubmatch(id)
		if m == nil {
			continue
		}
		ver, bld := numbers(m[1]), numbers(m[2])
		if ver[0] != a.Major {
			continue
		}
		if m[3] != a.Distribution {
			if !graalFamily[m[3]] {
				distributions[m[3]] = true
			}
			continue
		}
		if best == "" || compareNumbers(ver, bestVer) > 0 ||
			compareNumbers(ver, bestVer) == 0 && compareNumbers(bld, bestBld) > 0 {
			best, bestVer, bestBld = id, ver, bld
		}
	}
	if best != "" {
		return best, nil
	}
	if len(distributions) == 0 {
		return "", fmt.Errorf("%w %q : SDKMAN ne publie aucune version de Java %d", ErrJavaAlias, a.String(), a.Major)
	}
	names := make([]string, 0, len(distributions))
	for d := range distributions {
		names = append(names, d)
	}
	sort.Strings(names)
	return "", fmt.Errorf("%w %q : SDKMAN ne publie pas Java %d en %s (distributions : %s)",
		ErrJavaAlias, a.String(), a.Major, a.Distribution, strings.Join(names, ", "))
}

func numbers(s string) []int {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		out[i], _ = strconv.Atoi(p)
	}
	return out
}

// compareNumbers compare deux suites numériques composant par composant ; un
// préfixe précède la suite qui le prolonge.
func compareNumbers(a, b []int) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return len(a) - len(b)
}

// sdkmanPlatform est le nom que SDKMAN donne à la plateforme de la machine.
func sdkmanPlatform() (string, error) {
	switch runtime.GOARCH {
	case "amd64":
		return "linuxx64", nil
	case "arm64":
		return "linuxarm64", nil
	}
	return "", fmt.Errorf("architecture %s inconnue de SDKMAN : donner l'identifiant complet", runtime.GOARCH)
}

// maxSDKMANList borne la liste lue : quelques kilooctets en pratique.
const maxSDKMANList = 1 << 20

// SDKMANJavaVersions lit les identifiants Java que SDKMAN publie pour la
// plateforme de la machine. base est la racine de l'API (SDKMANAPI hors tests).
// Le mandataire HTTP de l'environnement est suivi.
func SDKMANJavaVersions(ctx context.Context, base string) ([]string, error) {
	platform, err := sdkmanPlatform()
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(base, "/") + "/candidates/java/" + platform + "/versions/all"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("liste des versions Java de SDKMAN injoignable : %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("liste des versions Java de SDKMAN : réponse %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSDKMANList+1))
	if err != nil {
		return nil, fmt.Errorf("liste des versions Java de SDKMAN : %w", err)
	}
	if len(body) > maxSDKMANList {
		return nil, fmt.Errorf("liste des versions Java de SDKMAN : réponse de plus de %d octets", maxSDKMANList)
	}
	var ids []string
	for _, id := range strings.Split(string(body), ",") {
		if id = strings.TrimSpace(id); id != "" && CheckVersion(id) == nil {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("liste des versions Java de SDKMAN vide ou illisible")
	}
	return ids, nil
}
