package sidebar

import (
	"fmt"
	"os"
	"strings"
	"time"

	"gentle-odd/internal/cliout"
	"gentle-odd/internal/profiles"
	"gentle-odd/internal/telemetry"
)

const (
	LangEN = "en"
	LangES = "es"
)

// ResolveLang resolves the UI language using precedence:
// flag > GENTLE_ODD_LANG env var > saved ui-prefs.json > "en".
func ResolveLang(flagLang string) (lang string, source string) {
	if norm := telemetry.NormalizeUILang(flagLang); norm != "" {
		return norm, "flag"
	}
	if norm := telemetry.NormalizeUILang(os.Getenv("GENTLE_ODD_LANG")); norm != "" {
		return norm, "env"
	}
	if saved := telemetry.LoadUILang(); saved != "" {
		return saved, "saved"
	}
	return LangEN, "default"
}

// ToggleLang toggles between English and Spanish.
func ToggleLang(cur string) string {
	if telemetry.NormalizeUILang(cur) == LangES {
		return LangEN
	}
	return LangES
}

func effectiveLang(lang string) string {
	if telemetry.NormalizeUILang(lang) == LangES {
		return LangES
	}
	return LangEN
}

type uiCopy struct {
	lblRepo   string
	lblView   string
	lblState  string
	lblCtx    string
	lblDiff   string
	lblRDD    string
	lblInfra  string
	noGitPar  string
	viewProj  string
	viewSess  string
	waiting   string
	working   string
	blocked   string
	idle      string
	ctxNA     string

	tasksTitle        string
	tasksNone         string
	tasksEmpty        string
	tasksEmptySession string

	jobsTitle     string
	jobsIdle      string
	jobsEmpty     string
	jobsRecent    string
	jobDefaultLbl string

	agentsTitle  string
	agentsIdle   string
	agentsEmpty  string
	agentsRecent string

	changesTitle   string
	diffNoGit      string
	diffNotGitRepo string
	diffClean      string
	fileSingular   string
	filePlural     string
	commitSingular string
	commitPlural   string
	engramOff      string
	engramMCP      string
	engramOK       string

	modelUsageTitle string
	noRunsYet       string
	noRunsRecorded  string
	unknownModel    string
	unpricedItem    string
	tokIn           string
	tokOut          string
	tokCache        string

	quotaTitle       string
	quotaUnavailable string
	quotaOfflineHint string
	quotaUsageLabel  string
	quotaDisabled    string
	quotaOffShort    string
	quotaFallbackGrp string
	quotaFallbackWin string
}

var copyEN = uiCopy{
	lblRepo:   "repo",
	lblView:   "view",
	lblState:  "state",
	lblCtx:    "ctx",
	lblDiff:   "diff",
	lblRDD:    "RDD",
	lblInfra:  "infra",
	noGitPar:  " (no git)",
	viewProj:  "project",
	viewSess:  "session",
	waiting:   "waiting",
	working:   "◐ working",
	blocked:   "⚠ blocked",
	idle:      "○ idle",
	ctxNA:     "──────────  n/a",

	tasksTitle:        "TASKS",
	tasksNone:         "(none)",
	tasksEmpty:        "(no active tasks)",
	tasksEmptySession: "no tasks in this session",

	jobsTitle:     "JOBS",
	jobsIdle:      "idle",
	jobsEmpty:     "(no recent jobs)",
	jobsRecent:    "recent",
	jobDefaultLbl: "command",

	agentsTitle:  "AGENTS",
	agentsIdle:   "idle",
	agentsEmpty:  "(no recent agents)",
	agentsRecent: "recent",

	changesTitle:   "CHANGES & REVIEW",
	diffNoGit:      "no git",
	diffNotGitRepo: "not a git repo",
	diffClean:      "clean",
	fileSingular:   "file",
	filePlural:     "files",
	commitSingular: "commit",
	commitPlural:   "commits",
	engramOff:      "Engram off",
	engramMCP:      "Engram mcp",
	engramOK:       "Engram ok",

	modelUsageTitle: "MODEL USAGE",
	noRunsYet:       "no runs yet",
	noRunsRecorded:  "(no agent runs recorded)",
	unknownModel:    "unknown",
	unpricedItem:    "n/a",
	tokIn:           "in",
	tokOut:          "out",
	tokCache:        "c",

	quotaTitle:       "QUOTA",
	quotaUnavailable: "unavailable",
	quotaOfflineHint: "(run agy usage --json when online)",
	quotaUsageLabel:  "agy usage",
	quotaDisabled:    "disabled",
	quotaOffShort:    "off",
	quotaFallbackGrp: "Quota",
	quotaFallbackWin: "window",
}

var copyES = uiCopy{
	lblRepo:   "repo",
	lblView:   "vista",
	lblState:  "estado",
	lblCtx:    "ctx",
	lblDiff:   "cambios",
	lblRDD:    "RDD",
	lblInfra:  "infra",
	noGitPar:  " (sin git)",
	viewProj:  "proyecto",
	viewSess:  "sesión",
	waiting:   "esperando",
	working:   "◐ trabajando",
	blocked:   "⚠ bloqueado",
	idle:      "○ inactivo",
	ctxNA:     "──────────  n/a",

	tasksTitle:        "TAREAS",
	tasksNone:         "(ninguna)",
	tasksEmpty:        "(sin tareas activas)",
	tasksEmptySession: "(sin tareas en esta sesión)",

	jobsTitle:     "TRABAJOS",
	jobsIdle:      "en espera",
	jobsEmpty:     "(sin trabajos recientes)",
	jobsRecent:    "recientes",
	jobDefaultLbl: "comando",

	agentsTitle:  "AGENTES",
	agentsIdle:   "en espera",
	agentsEmpty:  "(sin agentes recientes)",
	agentsRecent: "recientes",

	changesTitle:   "CAMBIOS Y REVISIÓN",
	diffNoGit:      "sin git",
	diffNotGitRepo: "sin repositorio git",
	diffClean:      "sin cambios",
	fileSingular:   "archivo",
	filePlural:     "archivos",
	commitSingular: "commit",
	commitPlural:   "commits",
	engramOff:      "Engram apagado",
	engramMCP:      "Engram mcp",
	engramOK:       "Engram activo",

	modelUsageTitle: "USO DE MODELOS",
	noRunsYet:       "sin ejecuciones aún",
	noRunsRecorded:  "(sin ejecuciones registradas)",
	unknownModel:    "desconocido",
	unpricedItem:    "sin tarifa",
	tokIn:           "ent",
	tokOut:          "sal",
	tokCache:        "c",

	quotaTitle:       "CUOTA",
	quotaUnavailable: "no disponible",
	quotaOfflineHint: "(ejecuta agy usage --json con red)",
	quotaUsageLabel:  "uso agy",
	quotaDisabled:    "inactiva",
	quotaOffShort:    "off",
	quotaFallbackGrp: "Cuota",
	quotaFallbackWin: "ventana",
}

func copyForLang(lang string) uiCopy {
	if effectiveLang(lang) == LangES {
		return copyES
	}
	return copyEN
}

func formatJobsRunning(n int, lang string) string {
	if effectiveLang(lang) == LangES {
		return fmt.Sprintf("%d en curso", n)
	}
	return fmt.Sprintf("%d running", n)
}

func formatAgentsActive(n int, lang string) string {
	if effectiveLang(lang) == LangES {
		if n == 1 {
			return "1 activo"
		}
		return fmt.Sprintf("%d activos", n)
	}
	return fmt.Sprintf("%d active", n)
}

func formatModelUsageRuns(n int, lang string) string {
	if effectiveLang(lang) == LangES {
		return fmt.Sprintf("%d ejec.", n)
	}
	return fmt.Sprintf("%d runs", n)
}

func formatModelUsageCacheHit(pct float64, short bool, lang string) string {
	if effectiveLang(lang) == LangES {
		return fmt.Sprintf("caché %.0f%%", pct)
	}
	if short {
		return fmt.Sprintf("hit %.0f%%", pct)
	}
	return fmt.Sprintf("cache hit %.0f%%", pct)
}

func formatModelUsageUnpriced(n int, lang string) string {
	if effectiveLang(lang) == LangES {
		return fmt.Sprintf(" (+%d sin tarifa)", n)
	}
	return fmt.Sprintf(" (+%d unpriced)", n)
}

func formatQuotaWindowForLang(win, lang string) string {
	if effectiveLang(lang) == LangES && strings.EqualFold(win, "weekly") {
		return "semanal"
	}
	return win
}

func formatAgeForLang(fetchedAt, now time.Time, lang string) string {
	isES := effectiveLang(lang) == LangES
	if fetchedAt.IsZero() {
		if isES {
			return "caché"
		}
		return "cached"
	}
	d := now.Sub(fetchedAt)
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		if isES {
			return fmt.Sprintf("hace %ds", int(d.Seconds()))
		}
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	}
	if d < time.Hour {
		if isES {
			return fmt.Sprintf("hace %dm", int(d.Minutes()))
		}
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	}
	if isES {
		return fmt.Sprintf("hace %dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dh ago", int(d.Hours()))
}

func formatResetCountdownForLang(resetRFC3339 string, now time.Time, lang string) string {
	s := sanitizeSingleLine(strings.TrimSpace(resetRFC3339))
	if s == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return ""
		}
	}
	d := t.Sub(now)
	if d <= 0 {
		return ""
	}
	prefix := "reset"
	if effectiveLang(lang) == LangES {
		prefix = "reinicio"
	}
	if d >= 24*time.Hour {
		days := int(d / (24 * time.Hour))
		hours := int((d % (24 * time.Hour)) / time.Hour)
		return fmt.Sprintf("%s %dd %dh", prefix, days, hours)
	}
	if d >= time.Hour {
		hours := int(d / time.Hour)
		mins := int((d % time.Hour) / time.Minute)
		return fmt.Sprintf("%s %dh %dm", prefix, hours, mins)
	}
	mins := int(d / time.Minute)
	if mins < 1 {
		mins = 1
	}
	return fmt.Sprintf("%s %dm", prefix, mins)
}

func shortRoleNameForLang(role, lang string) string {
	if effectiveLang(lang) != LangES {
		return shortRoleName(role)
	}
	clean := sanitizeSingleLine(strings.TrimSpace(role))
	switch clean {
	case "gentle-ai-worker":
		return "worker"
	case "gentle-ai-verify":
		return "verif."
	case "gentle-ai-explore":
		return "explor."
	case "review-risk":
		return "riesgo"
	case "review-reliability":
		return "confiab."
	case "review-readability":
		return "clarid."
	case "review-resilience":
		return "resil."
	case "jd-judge-a":
		return "juez-a"
	case "jd-judge-b":
		return "juez-b"
	case "jd-fix-agent":
		return "jd-fix"
	case "":
		return "agente"
	default:
		return clean
	}
}

func formatRDDTierForLang(tier, lang string) string {
	clean := sanitizeSingleLine(strings.TrimSpace(tier))
	if effectiveLang(lang) != LangES {
		if clean == "" {
			return "high_risk"
		}
		return clean
	}
	switch strings.ToLower(clean) {
	case "", "high_risk":
		return "riesgo alto"
	case "medium":
		return "riesgo medio"
	case "low":
		return "riesgo bajo"
	default:
		return clean
	}
}

func plainRDDStatusForLang(raw, lang string) string {
	clean := strings.ToLower(strings.TrimSpace(sanitizeSingleLine(raw)))
	if clean == "" {
		clean = "up to date"
	}
	if effectiveLang(lang) != LangES {
		return clean
	}
	return formatStatuslineRDDBadgeLabel(clean, LangES)
}

func formatRDDStatusTextForLang(snap *Snapshot, lang string, color bool) string {
	if effectiveLang(lang) != LangES {
		return formatRDDStatusText(snap, color)
	}
	status := strings.ToLower(strings.TrimSpace(sanitizeSingleLine(snap.RDDStatus)))
	lineage := sanitizeSingleLine(snap.RDDLineage)
	tier := sanitizeSingleLine(snap.RDDTier)

	withLineage := func(label, col string) string {
		if lineage != "" {
			return cliout.Style(label, col, color) + cliout.Style(" ("+lineage+")", cliout.Dim, color)
		}
		return cliout.Style(label, col, color)
	}

	switch status {
	case "acknowledged":
		return withLineage("✓ revisión confirmada", cliout.Green)
	case "approved":
		return withLineage("✓ aprobada (falta confirmar)", cliout.Green)
	case "frozen":
		return withLineage("◐ revisión en curso", cliout.Amber)
	case "correction_required":
		return withLineage("✗ requiere corrección", cliout.Red)
	case "escalated":
		return withLineage("⚠ escalada (requiere decisión)", cliout.Red)
	case "review_due":
		detail := formatRDDTierForLang(tier, LangES)
		return cliout.Style("⚠ revisión pendiente", cliout.Amber, color) + cliout.Style(" ("+detail+")", cliout.Dim, color)
	case "stale":
		return withLineage("⚠ cambios nuevos sin evaluar", cliout.Amber)
	case "off":
		return cliout.Style("○ desactivada", cliout.Dim, color)
	case "no git":
		return cliout.Style("— sin repositorio git", cliout.Dim, color)
	case "unavailable":
		return cliout.Style("⚠ no disponible", cliout.Amber, color)
	case "loading":
		return cliout.Style("○ cargando...", cliout.Dim, color)
	case "up to date", "already_reviewed", "":
		return cliout.Style("✓ al día", cliout.Green, color)
	default:
		return cliout.Style("○ "+status, cliout.Dim, color)
	}
}

// ResponseStyleLabel returns the localized display label for a response style.
func ResponseStyleLabel(lang, style string) string {
	if strings.EqualFold(strings.TrimSpace(style), profiles.StylePlain) {
		if effectiveLang(lang) == LangES {
			return "simple"
		}
		return "plain"
	}
	return "normal"
}

func footerTextForLang(innerW int, lang string) string {
	return footerTextForLangStyle(innerW, lang, "")
}

func footerTextForLangStyle(innerW int, lang, style string) string {
	styleLbl := ResponseStyleLabel(lang, style)
	var candidates []string
	if effectiveLang(lang) == LangES {
		candidates = []string{
			"1-6 plegar · v vista · s chat · l idioma · t " + styleLbl + " · r · q",
			"1-6 plegar · v vista · s chat · l · t " + styleLbl + " · r · q",
			"1-6 plegar · v · s · l ES · t " + styleLbl + " · r · q",
			"1-6 · v · s · l · t " + styleLbl + " · r · q",
			"1-6 · v · s · l · t · r · q",
			"l · t · r · q",
		}
	} else {
		candidates = []string{
			"1-6 fold · v view · s chat · l lang · t " + styleLbl + " · r · q quit",
			"1-6 fold · v view · s chat · l · t " + styleLbl + " · r · q quit",
			"1-6 fold · v view · s chat · l · t " + styleLbl + " · r · q",
			"1-6 fold · v · s chat · l · t " + styleLbl + " · r · q",
			"1-6 fold · v · s · l · t " + styleLbl + " · r · q",
			"1-6 · v · s · l · t " + styleLbl + " · r · q",
			"1-6 · v · s · l · t · r · q",
			"l · t · r · q",
		}
	}
	for _, cand := range candidates {
		if cliout.VisibleLen(cand) <= innerW {
			return cand
		}
	}
	return candidates[len(candidates)-1]
}

func formatStatuslineRDDBadgeLabel(rddStatus, lang string) string {
	clean := sanitizeSingleLine(strings.TrimSpace(rddStatus))
	low := strings.ToLower(clean)
	if effectiveLang(lang) == LangES {
		switch low {
		case "up to date", "already_reviewed":
			return "al día"
		case "acknowledged":
			return "confirmada"
		case "approved":
			return "aprobada"
		case "frozen":
			return "en curso"
		case "review_due":
			return "revisión pendiente"
		case "stale":
			return "cambios nuevos"
		case "correction_required":
			return "requiere corrección"
		case "escalated":
			return "escalada"
		case "off":
			return "desactivada"
		case "unavailable":
			return "no disponible"
		case "no git":
			return "sin git"
		case "loading":
			return "cargando..."
		default:
			return clean
		}
	}
	switch low {
	case "review_due":
		return "review due"
	default:
		return clean
	}
}

func formatStatuslineRDDBadgeForLang(rddStatus, lang string, color bool) string {
	clean := sanitizeSingleLine(strings.TrimSpace(rddStatus))
	low := strings.ToLower(clean)
	label := formatStatuslineRDDBadgeLabel(clean, lang)

	if effectiveLang(lang) == LangES {
		switch low {
		case "up to date", "already_reviewed", "acknowledged", "approved":
			return cliout.Style(label, cliout.Green, color)
		case "frozen", "review_due", "stale":
			return cliout.Style(label, cliout.Amber, color)
		case "correction_required", "escalated":
			return cliout.Style(label, cliout.Red, color)
		case "off", "unavailable", "no git", "loading":
			return cliout.Style(label, cliout.Dim, color)
		default:
			return cliout.StatusBadge(clean, color)
		}
	}

	switch low {
	case "up to date":
		return cliout.Style(label, cliout.Green, color)
	case "review_due", "stale":
		return cliout.Style(label, cliout.Amber, color)
	default:
		return cliout.StatusBadge(clean, color)
	}
}
