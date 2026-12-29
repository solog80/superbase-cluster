package epg

import "time"

// FilterForWindow filters a full EPG payload down to programs whose UTC
// occurrences overlap [fromUTC, toUTC). Preserves the exact `data.tv` and
// `data.radio` JSON shapes expected by the Flutter app.
func FilterForWindow(payload map[string]any, fromUTC, toUTC time.Time) map[string]any {
	data, _ := payload["data"].(map[string]any)
	if data == nil {
		data = map[string]any{}
	}

	tv, _ := data["tv"].(map[string]any)
	filteredTV := make(map[string]any, len(tv))
	for stationName, rawStation := range tv {
		station, ok := rawStation.(map[string]any)
		if !ok || station == nil {
			continue
		}
		rawPrograms, _ := station["programs"].([]any)
		kept := make([]any, 0, len(rawPrograms))
		for _, raw := range rawPrograms {
			prog, ok := raw.(map[string]any)
			if !ok || prog == nil {
				continue
			}
			if len(OccurrencesForWindow(prog, fromUTC, toUTC)) > 0 {
				kept = append(kept, prog)
			}
		}
		if len(kept) > 0 {
			stationCopy := make(map[string]any, len(station))
			for k, v := range station {
				stationCopy[k] = v
			}
			stationCopy["programs"] = kept
			filteredTV[stationName] = stationCopy
		}
	}

	radio, _ := data["radio"].(map[string]any)
	var filteredRadio any = map[string]any{}
	if len(radio) > 0 {
		rawRadioPrograms, _ := radio["programs"].([]any)
		keptRadio := make([]any, 0, len(rawRadioPrograms))
		for _, raw := range rawRadioPrograms {
			prog, ok := raw.(map[string]any)
			if !ok || prog == nil {
				continue
			}
			if len(OccurrencesForWindow(prog, fromUTC, toUTC)) > 0 {
				keptRadio = append(keptRadio, prog)
			}
		}
		radioCopy := make(map[string]any, len(radio))
		for k, v := range radio {
			radioCopy[k] = v
		}
		radioCopy["programs"] = keptRadio
		filteredRadio = radioCopy
	}

	newData := make(map[string]any, len(data)+2)
	for k, v := range data {
		newData[k] = v
	}
	newData["tv"] = filteredTV
	newData["radio"] = filteredRadio

	out := make(map[string]any, len(payload)+1)
	for k, v := range payload {
		out[k] = v
	}
	out["data"] = newData
	return out
}
