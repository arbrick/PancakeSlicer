package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

type ToolheadFilament struct {
	Type     string `json:"type,omitempty"`
	Vendor   string `json:"vendor,omitempty"`
	SubType  string `json:"sub_type,omitempty"`
	Color    string `json:"color,omitempty"`
	Empty    bool   `json:"empty,omitempty"`
	Unloaded bool   `json:"unloaded,omitempty"`
}

const maxToolheads = 16

const moonrakerToolheadQuery = "&print_task_config" +
	"&filament_motion_sensor%20e0_filament&filament_motion_sensor%20e1_filament" +
	"&filament_motion_sensor%20e2_filament&filament_motion_sensor%20e3_filament"

type moonrakerToolheadObjects struct {
	TaskConfig json.RawMessage `json:"print_task_config"`
	Sensor0    json.RawMessage `json:"filament_motion_sensor e0_filament"`
	Sensor1    json.RawMessage `json:"filament_motion_sensor e1_filament"`
	Sensor2    json.RawMessage `json:"filament_motion_sensor e2_filament"`
	Sensor3    json.RawMessage `json:"filament_motion_sensor e3_filament"`
}

var rgbaColour = regexp.MustCompile(`^#?([0-9a-fA-F]{6})([0-9a-fA-F]{2})?$`)

func rawList(raw json.RawMessage) []json.RawMessage {
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return nil
	}
	return list[:min(len(list), maxToolheads)]
}

func rawText(list []json.RawMessage, i int) string {
	var v string
	if i >= len(list) || json.Unmarshal(list[i], &v) != nil {
		return ""
	}
	if v = strings.TrimSpace(v); v == "NONE" {
		return ""
	}
	return v
}

func rawBool(raw json.RawMessage) *bool {
	var v *bool
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

func (o moonrakerToolheadObjects) toolheads() []ToolheadFilament {
	var config map[string]json.RawMessage
	if json.Unmarshal(o.TaskConfig, &config) != nil {
		return nil
	}
	types := rawList(config["filament_type"])
	if len(types) == 0 {
		return nil
	}
	vendors, subTypes := rawList(config["filament_vendor"]), rawList(config["filament_sub_type"])
	colours, exist := rawList(config["filament_color_rgba"]), rawList(config["filament_exist"])
	sensors := []json.RawMessage{o.Sensor0, o.Sensor1, o.Sensor2, o.Sensor3}
	out := make([]ToolheadFilament, len(types))
	for i := range out {
		var present *bool
		if i < len(exist) {
			present = rawBool(exist[i])
		}
		if present != nil && !*present {
			out[i].Empty = true
			continue
		}
		t := ToolheadFilament{Type: rawText(types, i), Vendor: rawText(vendors, i), SubType: rawText(subTypes, i)}
		if m := rgbaColour.FindStringSubmatch(rawText(colours, i)); m != nil && t.Type != "" {
			t.Color = "#" + strings.ToUpper(m[1])
		}
		if present != nil && i < len(sensors) {
			var sensor map[string]json.RawMessage
			if json.Unmarshal(sensors[i], &sensor) == nil {
				enabled, detected := rawBool(sensor["enabled"]), rawBool(sensor["filament_detected"])
				t.Unloaded = enabled != nil && *enabled && detected != nil && !*detected
			}
		}
		out[i] = t
	}
	return out
}

func toolheadSlotReports(toolheads []ToolheadFilament) []slotReport {
	out := make([]slotReport, len(toolheads))
	for i, t := range toolheads {
		r := slotReport{Slot: fmt.Sprintf("tool%d", i), Label: fmt.Sprintf("Toolhead %d", i+1), Unloaded: t.Unloaded}
		if t.Type != "" {
			var parts []string
			for _, part := range []string{t.Vendor, t.SubType, t.Type} {
				if part != "" {
					parts = append(parts, part)
				}
			}
			r.Tray = slotTray{Type: t.Type, Colour: t.Color, Name: strings.Join(parts, " ")}
		}
		out[i] = r
	}
	return out
}
