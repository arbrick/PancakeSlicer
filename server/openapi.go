package main

import (
	"encoding/json"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"
)

type apiOperation struct {
	method, path, id string
	input, output    any
	content          string
}

type revisionBody struct {
	Revision uint64 `json:"revision"`
}

type object map[string]any

func apiOperations() []apiOperation {
	return []apiOperation{
		{"get", "/healthz", "health", nil, nil, ""},
		{"get", "/about", "about", nil, nil, ""},
		{"get", "/openapi.json", "openAPI", nil, nil, ""},
		{"get", "/llms.txt", "llmsText", nil, nil, "text/plain"},
		{"post", "/files", "uploadFile", nil, map[string]string{}, "application/octet-stream"},
		{"put", "/files/{sha256}", "uploadDigest", nil, map[string]string{}, "application/octet-stream"},
		{"post", "/files/missing", "missingFiles", struct {
			SHA256 []string `json:"sha256"`
		}{}, struct {
			Missing []string `json:"missing"`
		}{}, ""},
		{"post", "/imports/url", "importURL", struct {
			URL     string `json:"url"`
			FileURL string `json:"fileUrl,omitempty"`
			Name    string `json:"name,omitempty"`
		}{}, object{}, ""},
		{"post", "/handoffs", "createHandoff", nil, HandoffRecord{}, "multipart/form-data"},
		{"get", "/handoffs/{id}", "getHandoff", nil, HandoffRecord{}, ""},
		{"delete", "/handoffs/{id}", "deleteHandoff", nil, nil, ""},
		{"post", "/handoffs/{id}/opened", "markHandoffOpened", nil, HandoffRecord{}, ""},
		{"get", "/slices", "listSlices", nil, []SliceView{}, ""},
		{"post", "/slices", "createSlice", SliceSpec{}, SliceView{}, ""},
		{"get", "/slices/{id}", "getSlice", nil, SliceView{}, ""},
		{"delete", "/slices/{id}", "deleteSlice", nil, nil, ""},
		{"get", "/slices/{id}/events", "followSlice", nil, nil, "text/event-stream"},
		{"get", "/slices/{id}/transitions", "sliceTransitions", nil, object{}, ""},
		{"post", "/slices/{id}/cancel", "cancelSlice", nil, SliceView{}, ""},
		{"post", "/slices/{id}/retry", "retrySlice", nil, SliceView{}, ""},
		{"get", "/slices/{id}/gcode", "downloadSlice", nil, nil, "application/octet-stream"},
		{"get", "/slices/{id}/moves", "getSliceMoves", nil, nil, "application/octet-stream"},
		{"get", "/slices/{id}/inspect", "inspectSlice", nil, SliceInspect{}, ""},
		{"get", "/slices/{id}/compare", "compareSlices", nil, SliceCompare{}, ""},
		{"get", "/slices/{id}/render", "renderSlice", nil, nil, "image/png"},
		{"get", "/slices/{id}/gcode-lines", "getGcodeLines", nil, nil, "application/octet-stream"},
		{"get", "/slices/{id}/surface-grid", "getSurfaceGrid", nil, object{}, ""},
		{"get", "/slices/{id}/bambu-mapping", "getBambuMapping", nil, object{}, ""},
		{"get", "/slices/{id}/exploded/{name}", "getExplodedPart", nil, nil, "application/octet-stream"},
		{"post", "/slices/{id}/send", "sendSlice", struct {
			Printer string `json:"printer"`
			Start   *bool  `json:"start,omitempty"`
		}{}, Transfer{}, ""},
		{"get", "/slices/{id}/send", "sliceTransfer", nil, Transfer{}, ""},
		{"get", "/slices/{id}/send/plan", "sendPlan", nil, object{}, ""},
		{"post", "/slices/{id}/send/cancel", "cancelSend", nil, Transfer{}, ""},
		{"get", "/destinations", "listDestinations", nil, destinationList{}, ""},
		{"post", "/slices/{id}/send-to/{destination}", "sendJobToDestination", destinationSend{}, destinationSent{}, ""},
		{"post", "/patch-preview", "patchPreview", SliceSpec{}, SliceView{}, ""},
		{"post", "/top-surfaces", "topSurfaces", struct {
			Head   string `json:"head"`
			Meshes []struct {
				SHA256 string  `json:"sha256"`
				RotZ   float64 `json:"rot_z"`
			} `json:"meshes"`
		}{}, object{}, ""},
		{"post", "/top-surfaces/plan", "planTopSurfaces", SliceSpec{}, SliceView{}, ""},
		{"post", "/resolve", "resolveProfiles", object{}, object{}, ""},
		{"get", "/options", "listOptions", nil, object{}, ""},
		{"get", "/options/tooltips", "optionTooltips", nil, object{}, ""},
		{"get", "/methods", "listMethods", nil, []methodDecision{}, ""},
		{"get", "/printers", "listPrinters", nil, object{}, ""},
		{"get", "/printers/{id}/status", "printerStatus", nil, PrinterStatus{}, ""},
		{"get", "/filaments", "listFilaments", nil, object{}, ""},
		{"get", "/processes", "listProcesses", nil, object{}, ""},
		{"get", "/printer-connections", "listConnections", nil, struct {
			Enabled     bool             `json:"enabled"`
			Connections []ConnectionView `json:"connections"`
		}{}, ""},
		{"post", "/printer-connections/discover", "discoverPrinters", nil, object{}, ""},
		{"post", "/printer-connections/test", "testConnection", connectionEdit{}, PrinterTest{}, ""},
		{"put", "/printer-connections/{printer}", "saveConnection", connectionEdit{}, object{}, ""},
		{"delete", "/printer-connections/{printer}", "deleteConnection", nil, nil, ""},
		{"post", "/printer-connections/{printer}/adopt", "adoptConnection", struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}{}, object{}, ""},
		{"post", "/printer-connections/{printer}/control", "controlPrinter", struct {
			Action string `json:"action" doc:"pause, resume or stop"`
		}{}, object{}, ""},
		{"post", "/printer-connections/{printer}/device", "deviceControl", struct {
			Control  string `json:"control" doc:"nozzle, bed, chamber, fan, speed (1-4) or light (0/1)"`
			Fan      string `json:"fan,omitempty"`
			Extruder *int   `json:"extruder,omitempty"`
			Value    *int   `json:"value"`
		}{}, object{}, ""},
		{"get", "/printer-connections/{printer}/camera", "listCameras", nil, object{}, ""},
		{"get", "/printer-connections/{printer}/camera/{camera}", "cameraStream", nil, nil, "multipart/x-mixed-replace"},
		{"get", "/printer-connections/{printer}/job-thumbnail", "jobThumbnail", nil, nil, "image/png"},
		{"post", "/printer-connections/{printer}/ams", "refreshAMS", nil, object{}, ""},
		{"post", "/printer-connections/{printer}/files", "sendFile", nil, Transfer{}, "application/octet-stream"},
		{"post", "/printer-connections/{printer}/tray", "setTray", struct {
			Slot     string `json:"slot"`
			Colour   string `json:"colour" doc:"Hex colour as #RRGGBB"`
			Filament string `json:"filament"`
		}{}, object{}, ""},
		{"get", "/printer-slots", "listPrinterSlots", nil, object{}, ""},
		{"get", "/printer-slots/{printer}", "printerSlots", nil, object{}, ""},
		{"put", "/printer-slots/{printer}/{slot}", "chooseSlotFilament", struct {
			Filament string `json:"filament"`
		}{}, object{}, ""},
		{"delete", "/printer-slots/{printer}/{slot}", "clearSlotFilament", nil, object{}, ""},
		{"post", "/slot-offer", "slotOffer", object{}, object{}, ""},
		{"get", "/printer-sends", "listSends", nil, struct {
			Sends []Transfer `json:"sends"`
			Total int        `json:"total"`
		}{}, ""},
		{"get", "/events", "liveEvents", nil, nil, "text/event-stream"},
		{"get", "/projects", "listProjects", nil, object{}, ""},
		{"get", "/projects/{id}", "getProject", nil, object{}, ""},
		{"put", "/projects/{id}", "saveProject", object{}, object{}, ""},
		{"post", "/projects/{id}/{action}", "projectAction", object{}, object{}, ""},
		{"get", "/project-leases/{id}", "getProjectLease", nil, object{}, ""},
		{"post", "/project-leases/{id}", "claimProjectLease", struct {
			Session string `json:"session"`
			Label   string `json:"label,omitempty"`
			Take    bool   `json:"take,omitempty"`
		}{}, object{}, ""},
		{"post", "/project-leases/{id}/release", "releaseProjectLease", struct {
			Session string `json:"session"`
		}{}, nil, ""},
		{"get", "/versions/{id}", "listVersions", nil, object{}, ""},
		{"get", "/versions/{id}/{v}", "getVersion", nil, object{}, ""},
		{"get", "/versions/{id}/{v}/summary", "versionSummary", nil, object{}, ""},
		{"post", "/versions/{id}/seal", "sealVersion", revisionBody{}, object{}, ""},
		{"post", "/versions/{id}/{v}/slice", "attachVersionSlice", struct {
			Revision uint64 `json:"revision"`
			Job      string `json:"jobId"`
		}{}, object{}, ""},
		{"post", "/versions/{id}/{v}/open-slice", "openVersionSlice", nil, object{}, ""},
		{"get", "/folders", "listFolders", nil, object{}, ""},
		{"post", "/folders", "createFolder", object{}, object{}, ""},
		{"patch", "/folders/{id}", "updateFolder", object{}, object{}, ""},
		{"post", "/folders/{id}/delete", "deleteFolder", object{}, object{}, ""},
		{"post", "/folders/move", "moveToFolder", object{}, object{}, ""},
		{"get", "/library", "getLibrary", nil, object{}, ""},
		{"put", "/library", "saveLibrary", object{}, object{}, ""},
		{"post", "/library/import", "previewLibraryImport", nil, object{}, "multipart/form-data"},
		{"post", "/library/import/resolve", "resolveLibraryImport", []object{}, object{}, ""},
		{"post", "/library/export", "exportLibrary", object{}, nil, "application/octet-stream"},
		{"get", "/print-catalog", "printCatalog", nil, object{}, ""},
		{"get", "/catalog/{kind}", "listCatalog", nil, object{}, ""},
		{"get", "/catalog/{kind}/{id}", "getCatalogEntry", nil, object{}, ""},
		{"get", "/user-heads", "listUserHeads", nil, object{}, ""},
		{"post", "/user-heads", "saveUserHead", object{}, object{}, ""},
		{"post", "/sessions", "signIn", struct {
			Token string `json:"token"`
		}{}, nil, ""},
		{"delete", "/sessions", "signOut", nil, nil, ""},
		{"post", "/tickets", "issueTicket", nil, struct {
			Ticket    string `json:"ticket"`
			ExpiresIn int    `json:"expires_in"`
		}{}, ""},
		{"get", "/tokens", "listTokens", nil, struct {
			Tokens []Token `json:"tokens"`
		}{}, ""},
		{"post", "/tokens", "createToken", tokenRequest{}, createdToken{}, ""},
		{"delete", "/tokens/{id}", "revokeToken", nil, nil, ""},
	}
}

var apiQueries = map[string][]string{
	"getSlice": {"request", "full"}, "listSlices": {"full"}, "downloadSlice": {"piece"}, "getSliceMoves": {"extended"}, "compareSlices": {"to"},
	"renderSlice": {"mode", "layer", "z", "bbox", "zoom", "color_by", "show_travels", "compare_to"}, "getGcodeLines": {"block"},
	"sendPlan": {"printer"}, "listMethods": {"printer"}, "listSends": {"printer", "offset", "limit"},
	"sendFile": {"name", "start"}, "listProjects": {"archived"}, "getProject": {"archived"},
}

func (op apiOperation) scope() string {
	path, _ := apiPath("/api/v1" + op.path)
	r, _ := http.NewRequest(strings.ToUpper(op.method), path, nil)
	return routeScope(r)
}

func (s *Server) openAPI(w http.ResponseWriter, r *http.Request) {
	operations := apiOperations()
	g := schemaGen{defs: map[string]any{}}
	g.defs["Problem"] = map[string]any{"type": "object", "required": []string{"type", "title", "status", "detail", "code"}, "properties": map[string]any{
		"type":  map[string]string{"type": "string", "format": "uri-reference"},
		"title": map[string]string{"type": "string"}, "status": map[string]string{"type": "integer"},
		"detail": map[string]string{"type": "string"}, "code": map[string]string{"type": "string"},
		"recovery": map[string]string{"type": "string"},
	}}
	g.defs["HandoffMeta"] = handoffMetaSchema()
	content := func(media string, schema any) map[string]any {
		return map[string]any{media: map[string]any{"schema": schema}}
	}
	binary := map[string]string{"type": "string", "format": "binary"}
	paths := map[string]map[string]any{}
	for _, route := range operations {
		responses := map[string]any{"default": map[string]any{"description": "Something went wrong", "content": content("application/problem+json", map[string]string{"$ref": "#/components/schemas/Problem"})}}
		op := map[string]any{"operationId": route.id, "responses": responses}
		if scope := route.scope(); scope != "" {
			op["x-scope"] = scope
		}
		parameters := []any{}
		for _, part := range strings.Split(route.path, "/") {
			if strings.HasPrefix(part, "{") {
				schema := map[string]any{"type": "string"}
				if part == "{action}" {
					schema["enum"] = []string{"rename", "duplicate", "archive", "restore"}
				}
				parameters = append(parameters, map[string]any{"name": strings.Trim(part, "{}"), "in": "path", "required": true, "schema": schema})
			}
		}
		if route.id == "createSlice" || route.id == "getSlice" {
			parameters = append(parameters, map[string]any{"name": "Prefer", "in": "header", "description": "wait=N, up to 60 seconds", "schema": map[string]string{"type": "string"}})
		}
		if route.id == "createSlice" {
			parameters = append(parameters, map[string]any{"name": "Idempotency-Key", "in": "header", "schema": map[string]string{"type": "string"}})
		}
		if route.id == "saveProject" || route.id == "projectAction" || route.id == "getProjectLease" {
			parameters = append(parameters, map[string]any{"name": sessionHeader, "in": "header", "description": "Your project lease session", "schema": map[string]string{"type": "string"}})
		}
		for _, name := range apiQueries[route.id] {
			parameters = append(parameters, map[string]any{"name": name, "in": "query", "schema": map[string]string{"type": "string"}})
		}
		if len(parameters) > 0 {
			op["parameters"] = parameters
		}
		if route.id == "health" || route.path == "/sessions" || route.scope() == "" {
			op["security"] = []any{}
		}
		status := "200"
		if route.method == "delete" && route.id != "clearSlotFilament" || route.id == "signIn" || route.id == "releaseProjectLease" {
			status = "204"
		}
		if route.id == "createToken" || route.id == "issueTicket" || route.id == "uploadFile" || route.id == "createHandoff" {
			status = "201"
		}
		if route.id == "retrySlice" || route.id == "sendSlice" || route.id == "cancelSend" || route.id == "patchPreview" || route.id == "planTopSurfaces" || route.id == "sendJobToDestination" {
			status = "202"
		}
		ok := map[string]any{"description": "Success"}
		if route.output != nil {
			ok["content"] = content("application/json", g.schema(reflect.TypeOf(route.output)))
		}
		if route.input != nil {
			op["requestBody"] = map[string]any{"required": true, "content": content("application/json", g.schema(reflect.TypeOf(route.input)))}
		}
		if route.content != "" {
			if route.method == "get" {
				ok["content"] = content(route.content, binary)
			} else if route.id == "createHandoff" {
				media := content(route.content, map[string]any{"type": "object", "required": []string{"file", "meta"}, "properties": map[string]any{
					"file": map[string]any{"type": "array", "minItems": 1, "maxItems": handoffMaxFiles, "items": binary},
					"meta": map[string]string{"$ref": "#/components/schemas/HandoffMeta"}}})
				media[route.content].(map[string]any)["encoding"] = map[string]any{
					"file": map[string]string{"contentType": "application/octet-stream"}, "meta": map[string]string{"contentType": "application/json"}}
				op["requestBody"] = map[string]any{"required": true, "content": media}
			} else if route.content == "multipart/form-data" {
				op["requestBody"] = map[string]any{"required": true, "content": content(route.content, map[string]any{"type": "object",
					"properties": map[string]any{"file": map[string]any{"type": "array", "items": binary}}})}
			} else if route.input == nil {
				op["requestBody"] = map[string]any{"required": true, "content": content(route.content, binary)}
			} else {
				ok["content"] = content(route.content, binary)
			}
		}
		responses[status] = ok
		if route.id == "createSlice" {
			header := map[string]any{"schema": map[string]string{"type": "string"}}
			ok["headers"] = map[string]any{"Location": header, "Preference-Applied": header}
			responses["202"] = ok
		}
		if route.id == "uploadDigest" {
			responses["201"] = ok
		}
		if route.id == "deleteSlice" {
			responses["202"] = map[string]any{"description": "Cancelling", "content": content("application/json", map[string]any{"type": "object",
				"properties": map[string]any{"id": map[string]string{"type": "string"}, "state": map[string]string{"type": "string"}}})}
		}
		if paths[route.path] == nil {
			paths[route.path] = map[string]any{}
		}
		paths[route.path][route.method] = op
	}
	writeJSON(w, 200, map[string]any{
		"openapi": "3.1.0", "info": map[string]string{"title": "PancakeSlicer API", "version": "1.0.0"},
		"servers": []map[string]string{{"url": apiBase(r)}}, "paths": paths,
		"security": []any{map[string]any{"bearerAuth": []string{}}, map[string]any{"sessionCookie": []string{}}, map[string]any{}},
		"components": map[string]any{"schemas": g.defs, "securitySchemes": map[string]any{
			"bearerAuth":    map[string]string{"type": "http", "scheme": "bearer"},
			"sessionCookie": map[string]string{"type": "apiKey", "in": "cookie", "name": sessionCookie},
		}},
	})
}

type schemaGen struct{ defs map[string]any }

var (
	rawMessageType = reflect.TypeOf(json.RawMessage{})
	timeType       = reflect.TypeOf(time.Time{})
	customSchemas  = map[reflect.Type]map[string]any{
		reflect.TypeOf(handoffMetaJSON{}): {"$ref": "#/components/schemas/HandoffMeta"},
		reflect.TypeOf(ProfileRef{}): {"description": "A library ID or name, a bundled preset name, or an inline Orca profile",
			"oneOf": []any{map[string]string{"type": "string"}, map[string]string{"type": "object"}}},
		reflect.TypeOf(FilamentRefs{}): {"oneOf": []any{map[string]any{"const": "loaded"},
			map[string]any{"type": "array", "items": map[string]any{"oneOf": []any{map[string]string{"type": "string"}, map[string]string{"type": "object"}}}}}},
	}
)

func (g *schemaGen) schema(t reflect.Type) map[string]any {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if s, ok := customSchemas[t]; ok {
		return s
	}
	switch {
	case t == rawMessageType || t.Kind() == reflect.Interface:
		return map[string]any{}
	case t == timeType:
		return map[string]any{"type": "string", "format": "date-time"}
	}
	switch t.Kind() {
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Slice, reflect.Array:
		return map[string]any{"type": "array", "items": g.schema(t.Elem())}
	case reflect.Map:
		return map[string]any{"type": "object", "additionalProperties": g.schema(t.Elem())}
	case reflect.Struct:
		name := t.Name()
		if name == "" {
			return g.object(t)
		}
		ref := map[string]any{"$ref": "#/components/schemas/" + name}
		if _, done := g.defs[name]; !done {
			g.defs[name] = map[string]any{}
			g.defs[name] = g.object(t)
		}
		return ref
	}
	return map[string]any{}
}

func (g *schemaGen) object(t reflect.Type) map[string]any {
	props, required := map[string]any{}, []string{}
	var walk func(reflect.Type)
	walk = func(t reflect.Type) {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			tag := f.Tag.Get("json")
			if t == reflect.TypeOf(Token{}) && f.Name == "Hash" {
				continue
			}
			if tag == "-" {
				continue
			}
			if f.Anonymous && tag == "" {
				ft := f.Type
				if ft.Kind() == reflect.Pointer {
					ft = ft.Elem()
				}
				if ft.Kind() == reflect.Struct {
					walk(ft)
					continue
				}
			}
			if !f.IsExported() {
				continue
			}
			name, opts, _ := strings.Cut(tag, ",")
			if name == "" {
				name = f.Name
			}
			s := g.schema(f.Type)
			if d := f.Tag.Get("doc"); d != "" {
				if _, ref := s["$ref"]; ref {
					s = map[string]any{"allOf": []any{s}, "description": d}
				} else {
					c := map[string]any{"description": d}
					for k, v := range s {
						c[k] = v
					}
					s = c
				}
			}
			props[name] = s
			if !strings.Contains(opts, "omitempty") && !strings.Contains(opts, "omitzero") && f.Type.Kind() != reflect.Pointer {
				required = append(required, name)
			}
		}
	}
	walk(t)
	out := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		sort.Strings(required)
		out["required"] = required
	}
	return out
}
