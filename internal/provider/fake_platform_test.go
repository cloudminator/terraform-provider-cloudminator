package provider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePlatform is an in-memory stand-in for the uniform resource API,
// just faithful enough for the provider's CRUD paths: async create
// (Creating → Running on the next GET), :update / :resize / :start / :stop, and
// async delete (Deleting → 404).
type fakePlatform struct {
	mu        sync.Mutex
	items     map[string]map[string]any // path → envelope
	seq       int
	deleting  map[string]bool
	lastBody  map[string]map[string]any // "<kind>:<action>" → last request body
	createdBy map[string]string         // Idempotency-Key → path

	// noDefaultNetwork: a VM created without a subnet stays without one.
	noDefaultNetwork bool
	// regions and images are the public catalogs. An empty one answers 404.
	regions []map[string]any
	images  []string
}

func newFakePlatform(t *testing.T, opts ...func(*fakePlatform)) *httptest.Server {
	t.Helper()
	f := &fakePlatform{
		items: map[string]map[string]any{}, deleting: map[string]bool{},
		lastBody: map[string]map[string]any{}, createdBy: map[string]string{},
	}
	for _, o := range opts {
		o(f)
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return srv
}

// withCatalog offers two regions; only eu-central-1 can turn SNAT off.
func withCatalog(f *fakePlatform) {
	region := func(id string, snat bool) map[string]any {
		caps := map[string]any{"compute": true, "storage": true, "subnetSnat": snat}
		return map[string]any{"id": id, "capabilities": caps, "zones": []any{map[string]any{"id": id + "a", "capabilities": caps}}}
	}
	f.regions = []map[string]any{region("eu-central-1", true), region("eu-north-1", false)}
	f.images = []string{"debian-13", "debian-12"}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// add stores a new resource in phase Creating and returns it.
func (f *fakePlatform) add(org, project, kind, id, name string, tags any, spec, observed map[string]any) map[string]any {
	if id == "" {
		f.seq++
		id = fmt.Sprintf("%s-%024x", strings.TrimSuffix(kind, "s"), f.seq)
	}
	observed["simulated"] = true
	env := map[string]any{
		"metadata": map[string]any{
			"id": id, "kind": kind, "org": org, "project": project, "name": name, "tags": tags,
			"createdAt": time.Now().UTC(), "updatedAt": time.Now().UTC(),
		},
		"spec":   spec,
		"status": map[string]any{"phase": "Creating", "observed": observed},
	}
	f.items[fmt.Sprintf("/v1/orgs/%s/projects/%s/%s/%s", org, project, kind, id)] = env
	return env
}

func (f *fakePlatform) addSubnet(org, project, name string, tags any, spec map[string]any) map[string]any {
	for k, v := range map[string]any{"cidr": "10.0.0.0/24", "gateway": "10.0.0.1", "snat": true, "dhcp": true} {
		if spec[k] == nil {
			spec[k] = v
		}
	}
	vpc := f.items[fmt.Sprintf("/v1/orgs/%s/projects/%s/vpcs/%s", org, project, spec["vpcId"])]
	region := vpc["spec"].(map[string]any)["region"]
	return f.add(org, project, "subnets", "", name, tags, spec, map[string]any{"region": region})
}

// defaultSubnet returns the id of the project's default subnet in region, creating it
// and its VPC when there is none.
func (f *fakePlatform) defaultSubnet(org, project, region string) string {
	for _, env := range f.items {
		m := env["metadata"].(map[string]any)
		if m["kind"] == "subnets" && m["org"] == org && m["project"] == project && env["spec"].(map[string]any)["defaultFor"] == region {
			return m["id"].(string)
		}
	}
	vpc := f.add(org, project, "vpcs", "", "default", nil, map[string]any{"cidr": "10.0.0.0/24", "region": region, "defaultFor": region}, map[string]any{})
	subnet := f.addSubnet(org, project, "default", nil, map[string]any{"vpcId": vpc["metadata"].(map[string]any)["id"], "defaultFor": region})
	return subnet["metadata"].(map[string]any)["id"].(string)
}

// place gives a new VM its network, or says why it can't have the one it asks for.
func (f *fakePlatform) place(org, project string, spec, observed map[string]any) string {
	id, _ := spec["subnetId"].(string)
	ip, _ := spec["ip"].(string)
	if id == "" {
		if ip != "" {
			return "spec.ip needs spec.subnetId"
		}
		if spec["region"] == nil {
			spec["region"] = "eu-central-1"
		}
		if f.noDefaultNetwork {
			return ""
		}
		id = f.defaultSubnet(org, project, spec["region"].(string))
		spec["subnetId"] = id
	}
	subnet, ok := f.items[fmt.Sprintf("/v1/orgs/%s/projects/%s/subnets/%s", org, project, id)]
	if !ok {
		return fmt.Sprintf("subnet %q not found", id)
	}
	spec["region"] = subnet["status"].(map[string]any)["observed"].(map[string]any)["region"]
	if ip == "" {
		if subnet["spec"].(map[string]any)["dhcp"] == false {
			return "this subnet has no DHCP"
		}
		observed["address"] = "10.0.0.15"
		return ""
	}
	spec["ip"] = ip + "/24"
	observed["address"] = ip
	return ""
}

func (f *fakePlatform) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/v1/regions" && f.regions != nil {
		writeJSON(w, http.StatusOK, map[string]any{"regions": f.regions})
		return
	}
	if r.URL.Path == "/v1/images" && f.images != nil {
		images := []map[string]string{}
		for _, id := range f.images {
			images = append(images, map[string]string{"id": id})
		}
		writeJSON(w, http.StatusOK, map[string]any{"images": images})
		return
	}
	if r.Header.Get("Authorization") != "Bearer cm_test" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "no principal"})
		return
	}
	// /v1/orgs/{org}/projects/{project}/{kind}[/{id}[:{action}]]
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/orgs/"), "/")
	if len(parts) < 4 || parts[1] != "projects" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no route"})
		return
	}
	org, project, kind := parts[0], parts[2], parts[3]
	base := fmt.Sprintf("/v1/orgs/%s/projects/%s/%s", org, project, kind)
	var body map[string]any
	if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
		_ = json.Unmarshal(raw, &body)
	}

	if len(parts) == 4 && r.Method == http.MethodGet {
		items := []any{}
		for p, env := range f.items {
			if strings.HasPrefix(p, base+"/") {
				items = append(items, env)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
		return
	}
	if len(parts) == 4 && r.Method == http.MethodPost {
		if p, ok := f.createdBy[r.Header.Get("Idempotency-Key")]; ok && r.Header.Get("Idempotency-Key") != "" {
			w.Header().Set("Idempotent-Replayed", "true")
			writeJSON(w, http.StatusOK, f.items[p])
			return
		}
		name, _ := body["name"].(string)
		id := ""
		if kind == "buckets" {
			id = name
		}
		if kind == "secrets" {
			f.seq++
			id = fmt.Sprintf("secret-%024x", f.seq)
		}
		if _, exists := f.items[base+"/"+id]; exists {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "already exists"})
			return
		}
		spec, _ := body["spec"].(map[string]any)
		if spec == nil {
			spec = map[string]any{}
		}
		observed := map[string]any{}
		var env map[string]any
		switch kind {
		case "secrets":
			if r, _ := spec["region"].(string); r == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "spec.region is required"})
				return
			}
			spec["path"] = org + "/" + project + "/" + id
			observed["version"] = 1
		case "buckets":
			if spec["region"] == nil {
				spec["region"] = "eu-central-1"
			}
			observed["endpoint"] = "https://s3.example.test/" + name
			observed["s3Name"] = name
		case "vms":
			if why := f.place(org, project, spec, observed); why != "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": why})
				return
			}
			if spec["diskGB"] == nil {
				spec["diskGB"] = 20
			}
		case "vpcs":
			if spec["cidr"] == nil {
				spec["cidr"] = "10.0.0.0/22"
			}
		case "subnets":
			env = f.addSubnet(org, project, name, body["tags"], spec)
		}
		if env == nil {
			env = f.add(org, project, kind, id, name, body["tags"], spec, observed)
		}
		if k := r.Header.Get("Idempotency-Key"); k != "" {
			f.createdBy[k] = base + "/" + env["metadata"].(map[string]any)["id"].(string)
		}
		writeJSON(w, http.StatusAccepted, env)
		return
	}
	if len(parts) != 5 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "no route"})
		return
	}
	id, action, _ := strings.Cut(parts[4], ":")
	p := base + "/" + id
	env, ok := f.items[p]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": kind + " not found"})
		return
	}
	status := env["status"].(map[string]any)
	spec := env["spec"].(map[string]any)
	meta := env["metadata"].(map[string]any)

	switch {
	case r.Method == http.MethodGet:
		if f.deleting[p] {
			delete(f.items, p)
			delete(f.deleting, p)
			writeJSON(w, http.StatusNotFound, map[string]string{"error": kind + " not found"})
			return
		}
		if status["phase"] == "Creating" {
			status["phase"] = "Running"
		}
		writeJSON(w, http.StatusOK, env)
	case r.Method == http.MethodDelete:
		status["phase"] = "Deleting"
		f.deleting[p] = true
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "deleting"})
	case r.Method == http.MethodPost && action != "":
		f.lastBody[kind+":"+action] = body
		switch action {
		case "update":
			if n, ok := body["name"]; ok {
				meta["name"] = n
			}
			if t, ok := body["tags"]; ok {
				meta["tags"] = t
			}
			for _, k := range []string{"snat", "dhcp"} {
				if v, ok := body[k]; ok {
					spec[k] = v
				}
			}
			if s, ok := body["spec"].(map[string]any); ok {
				for k, v := range s {
					spec[k] = v
				}
			}
		case "resize":
			if s, ok := body["size"]; ok {
				spec["size"] = s
			}
			if d, ok := body["diskGB"]; ok {
				spec["diskGB"] = d
			}
		case "start":
			status["phase"] = "Running"
		case "stop":
			status["phase"] = "Stopped"
		default:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported action " + action})
			return
		}
		writeJSON(w, http.StatusOK, env)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}
