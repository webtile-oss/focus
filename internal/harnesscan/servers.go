package harnesscan

import (
	"encoding/json"
	"net/url"
	"sort"
	"strings"
)

// entry is the part of an MCP server definition that the scan keeps. The definitions also hold arguments, environment
// values and headers; entry has no field for them, so they cannot reach a Result.
type entry struct {
	command  string
	typ      string
	url      string
	exposure string
	disabled bool
	// forwardedEnv holds the names of the variables that the tool passes to the server. Never their values.
	forwardedEnv []string
}

// entryFromJSON reads the kept fields of one JSON server definition. A definition that is not an object gives the zero
// entry.
func entryFromJSON(raw json.RawMessage) entry {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return entry{}
	}
	e := entry{
		typ:      strings.ToLower(jsonString(m["type"])),
		url:      jsonString(m["url"]),
		exposure: jsonString(m["exposure"]),
	}
	if e.typ == "" {
		e.typ = strings.ToLower(jsonString(m["transport"]))
	}
	e.command = jsonString(m["command"])
	if e.command == "" {
		// opencode writes the command and its arguments as one array; the first element is the executable.
		var argv []string
		if json.Unmarshal(m["command"], &argv) == nil && len(argv) > 0 {
			e.command = argv[0]
		}
	}
	if v, ok := jsonBool(m["disabled"]); ok && v {
		e.disabled = true
	}
	if v, ok := jsonBool(m["enabled"]); ok && !v {
		e.disabled = true
	}
	return e
}

// entryFromTOML reads the kept fields of one TOML server table.
func entryFromTOML(v any) entry {
	t, ok := v.(map[string]any)
	if !ok {
		return entry{}
	}
	str := func(key string) string {
		s, _ := t[key].(string)
		return s
	}
	e := entry{command: str("command"), typ: strings.ToLower(str("type")), url: str("url")}
	if enabled, ok := t["enabled"].(bool); ok && !enabled {
		e.disabled = true
	}
	if names, ok := t["env_vars"].([]any); ok {
		for _, n := range names {
			if name, ok := n.(string); ok {
				e.forwardedEnv = append(e.forwardedEnv, name)
			}
		}
	}
	return e
}

// jsonEntries converts a JSON object of server definitions.
func jsonEntries(raw map[string]json.RawMessage) map[string]entry {
	out := make(map[string]entry, len(raw))
	for name, def := range raw {
		out[name] = entryFromJSON(def)
	}
	return out
}

// tomlEntries converts the mcp_servers table of a TOML document.
func tomlEntries(doc map[string]any) map[string]entry {
	servers, _ := doc["mcp_servers"].(map[string]any)
	out := make(map[string]entry, len(servers))
	for name, def := range servers {
		out[name] = entryFromTOML(def)
	}
	return out
}

// remoteHost returns the scheme and host of rawURL, without user information, path or query; "" when it has no host.
func remoteHost(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// transport names how the server is reached.
func transport(e entry) string {
	switch e.typ {
	case "stdio", "local":
		return "stdio"
	case "http", "streamable-http", "streamablehttp", "remote":
		return "http"
	case "sse":
		return "sse"
	}
	switch {
	case e.url != "":
		return "http"
	case e.command != "":
		return "stdio"
	default:
		return ""
	}
}

// record adds the entries read from source to h: the product's own entry becomes a Server, checked for problems, and an
// entry whose name matches a competing fragment becomes a Competitor.
func (s *scanner) record(h *Harness, scope, source string, entries map[string]entry) {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		e := entries[name]
		if name != s.p.ServerKey {
			s.addCompeting(h, name, "server", source)
			continue
		}
		srv := Server{
			Name:      name,
			Scope:     scope,
			Source:    source,
			Transport: transport(e),
			Command:   e.command,
			Remote:    remoteHost(e.url),
			Disabled:  e.disabled,
			Exposure:  e.exposure,

			ForwardedEnv: e.forwardedEnv,
		}
		if e.command != "" {
			srv.CommandState = s.classifyCommand(e.command)
		}
		h.Servers = append(h.Servers, srv)
		s.checkServer(h, srv)
	}
}

// checkServer adds the findings about one entry of the product.
func (s *scanner) checkServer(h *Harness, srv Server) {
	where := srv.Source + " (" + srv.Scope + " scope)"
	if srv.Disabled {
		s.add(h, CodeServerDisabled, SeverityWarn, srv.Source, s.p.ServerKey+" is switched off in "+where+", so the tool does not start it")
	}
	switch srv.CommandState {
	case CommandMissing:
		s.add(h, CodeCommandMissing, SeverityError, srv.Source, "the command of "+s.p.ServerKey+" in "+where+" is "+srv.Command+", which does not exist (ENOENT); the tool cannot start the server. Run setup again to register the installed binary")
	case CommandNotExecutable:
		s.add(h, CodeCommandNotExecutable, SeverityError, srv.Source, "the command of "+s.p.ServerKey+" in "+where+" is "+srv.Command+", which cannot be run")
	case CommandRelative:
		s.add(h, CodeCommandRelative, SeverityWarn, srv.Source, "the command of "+s.p.ServerKey+" in "+where+" is the relative path "+srv.Command+", which resolves differently depending on the folder the tool starts in")
	case CommandBareMissing:
		s.add(h, CodeCommandNotFound, SeverityError, srv.Source, "the command of "+s.p.ServerKey+" in "+where+" is the bare name "+srv.Command+", which no folder of PATH holds; the tool cannot start the server")
	case CommandBareOffPath:
		s.add(h, CodeCommandNotFound, SeverityError, srv.Source, "the command of "+s.p.ServerKey+" in "+where+" is the bare name "+srv.Command+", which only a folder outside PATH holds; the tool cannot start the server from a program that has a minimal PATH. Register the absolute path")
	case CommandBareOnPath:
		if s.env.GOOS == "darwin" {
			s.add(h, CodeBareCommandMacOSGUI, SeverityWarn, srv.Source, "the command of "+s.p.ServerKey+" in "+where+" is the bare name "+srv.Command+". It resolves in a shell, but a tool started from the macOS desktop gets PATH=/usr/bin:/bin and fails with exit status 127. Register the absolute path")
		}
	}
}
