package ui

import (
	"net/http"
	"strings"

	"github.com/leonp92/golem/internal/models"
	"github.com/leonp92/golem/internal/orchestrator/db"
)

type option struct{ Value, Label string }

type optionGroup struct {
	Label   string
	Options []option
}

type modelSelect struct {
	Field, Label, Empty, Chosen string
	Groups                      []optionGroup
}

type modelPickerData struct {
	Backends   []db.BackendCatalog
	Backend    string
	Unreported bool
	Catalog    models.Catalog
	Default    modelSelect
	Stages     []modelSelect
}

func modelPicker(fleet db.Fleet, backend string, sel map[string]string) modelPickerData {
	out := modelPickerData{Backends: fleet.Backends()}
	if len(out.Backends) == 0 {
		return out
	}
	out.Backend = backend
	cat, ok := fleet.Catalog(backend)
	if !ok && backend != "" {
		out.Unreported = true
		return out
	}
	if !ok {
		out.Backend = out.Backends[0].Name
		cat = out.Backends[0].Catalog
	}
	out.Catalog = cat

	fallback, _ := models.Resolve(cat, nil)
	out.Default = modelSelect{
		Field:  models.FieldPrefix + models.DefaultKey,
		Empty:  "Per-stage defaults",
		Chosen: sel[models.DefaultKey],
		Groups: modelGroups(out.Backends, out.Backend, cat, sel[models.DefaultKey]),
	}
	for _, st := range models.Stages {
		empty := "Default (vendor)"
		if id := fallback[st]; id != "" {
			empty = "Default (" + id + ")"
		}
		out.Stages = append(out.Stages, modelSelect{
			Field:  models.FieldPrefix + string(st),
			Label:  string(st),
			Empty:  empty,
			Chosen: sel[string(st)],
			Groups: modelGroups(out.Backends, out.Backend, cat, sel[string(st)]),
		})
	}
	return out
}

type singleSelect struct {
	Select  modelSelect
	Backend string
	Show    bool
}

func singleModelSelect(p modelPickerData, field, label string) singleSelect {
	return singleSelect{
		Select: modelSelect{Field: field, Label: label, Empty: "unchanged",
			Groups: modelGroups(p.Backends, p.Backend, p.Catalog, "")},
		Backend: p.Backend,
		Show:    len(p.Backends) > 0 && p.Catalog.SupportsSelection,
	}
}

func (h *Handlers) modelSelects(w http.ResponseWriter, r *http.Request) {
	fleet, err := db.LoadFleet(h.DB)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	sel, backend := models.FromValues(r.URL.Query())
	picker := modelPicker(fleet, backend, sel)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.tmpls["ticket_new"].ExecuteTemplate(w, "model_selects", picker); err != nil {
		http.Error(w, "template error", http.StatusInternalServerError)
	}
}

func ticketModels(fleet db.Fleet, t db.Ticket, assigned *db.Shem) map[models.Stage]string {
	sel := t.ModelSelections()
	if assigned != nil {
		if t.ModelBackend != "" && t.ModelBackend != assigned.Backend {
			sel = nil
		}
		out, _ := models.Resolve(assigned.ModelCatalog(), sel)
		return out
	}
	cat, ok := fleet.Catalog(t.ModelBackend)
	if !ok && t.ModelBackend == "" {
		if b := fleet.Backends(); len(b) > 0 {
			cat = b[0].Catalog
		}
	}
	out, _ := models.Resolve(cat, sel)
	return out
}

type stageModel struct{ Stage, Model string }

func inStageOrder(m map[models.Stage]string) []stageModel {
	out := make([]stageModel, 0, len(models.Stages))
	for _, st := range models.Stages {
		out = append(out, stageModel{Stage: string(st), Model: m[st]})
	}
	return out
}

func modelGroups(fleet []db.BackendCatalog, backend string, cat models.Catalog, chosen string) []optionGroup {
	multi := len(fleet) > 1
	chosenTier, chosenIsTier := models.TierRef(chosen)
	var sizes []option
	listed := false
	for _, t := range cat.Tiers {
		if multi || (chosenIsTier && t == chosenTier) {
			sizes = append(sizes, option{Value: models.TierValue(t), Label: sizeLabel(fleet, t)})
			listed = listed || t == chosenTier
		}
	}
	if chosenIsTier && !listed {
		sizes = append(sizes, option{Value: chosen, Label: sizeLabel(fleet, chosenTier)})
	}
	var groups []optionGroup
	if len(sizes) > 0 {
		groups = append(groups, optionGroup{Label: "Any shem, by size", Options: sizes})
	}
	label := "Models"
	if multi {
		label = "Only " + backend + " shems"
	}
	group := optionGroup{Label: label}
	for _, m := range cat.Models {
		group.Options = append(group.Options, option{Value: m.ID, Label: m.Label})
	}
	return append(groups, group)
}

func sizeLabel(fleet []db.BackendCatalog, t models.Tier) string {
	var on []string
	for _, b := range fleet {
		if id := b.Catalog.ForTier(t); id != "" {
			on = append(on, id+" on "+b.Name)
		}
	}
	if len(on) == 0 {
		return string(t)
	}
	return string(t) + " — " + strings.Join(on, ", ")
}

func revisePicker(p modelPickerData, assigned *db.Shem) modelPickerData {
	if assigned == nil {
		return p
	}
	cat := assigned.ModelCatalog()
	p.Backend, p.Catalog, p.Backends = assigned.Backend, cat, nil
	if assigned.Backend != "" {
		p.Backends = []db.BackendCatalog{{Name: assigned.Backend, Catalog: cat}}
	}
	return p
}
