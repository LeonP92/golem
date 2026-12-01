package models

import "net/url"

const FieldPrefix = "model_"

const BackendField = FieldPrefix + "backend"

func FromValues(v url.Values) (map[string]string, string) {
	sel := map[string]string{}
	if got := v.Get(FieldPrefix + DefaultKey); got != "" {
		sel[DefaultKey] = got
	}
	for _, st := range Stages {
		if got := v.Get(FieldPrefix + string(st)); got != "" {
			sel[string(st)] = got
		}
	}
	return sel, v.Get(BackendField)
}
