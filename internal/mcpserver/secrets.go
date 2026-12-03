package mcpserver

import (
	"context"
	"net/http"
	"net/url"

	"github.com/attisvalentin/supacraft/internal/envref"
	"github.com/attisvalentin/supacraft/internal/handler"
	"github.com/attisvalentin/supacraft/internal/project"
	"github.com/attisvalentin/supacraft/internal/remote"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// lookupEnv reads one variable visible to the project: its .env, overridden
// by the process environment.
func lookupEnv(p *project.Project, name string) string {
	return p.Env()[name]
}

// checkSecrets lists the "${NAME}" secrets the project references and which
// are set — on the central server when SUPACRAFT_SERVER is configured,
// otherwise in .env. Names only, never values.
func (s *server) checkSecrets(ctx context.Context) (*mcp.CallToolResult, any, error) {
	p, err := project.Load(s.opts.Dir)
	if err != nil {
		return nil, nil, err
	}
	referenced := envref.Names(p.Raw["api_settings"])

	if srv := lookupEnv(p, "SUPACRAFT_SERVER"); srv != "" {
		c, err := remote.New(srv, lookupEnv(p, "SUPACRAFT_ADMIN_SECRET"))
		if err != nil {
			return nil, nil, err
		}
		var st handler.SecretsStatus
		if err := c.Do(ctx, http.MethodGet, "/admin/tenants/"+url.PathEscape(p.TenantID())+"/secrets", nil, &st); err != nil {
			return nil, nil, err
		}
		return jsonResult(map[string]any{
			"server":     srv,
			"referenced": st.Referenced,
			"set":        st.Set,
			"missing":    st.Missing,
			"note":       "The user sets a missing secret with `supacraft secrets set NAME --server=" + srv + "` (hidden input); never ask for the value in chat.",
		}), nil, nil
	}

	env := p.Env()
	set := []string{}
	missing := []string{}
	for _, name := range referenced {
		if env[name] != "" {
			set = append(set, name)
		} else {
			missing = append(missing, name)
		}
	}
	return jsonResult(map[string]any{
		"referenced": referenced,
		"set":        set,
		"missing":    missing,
		"note":       "The user sets a missing secret in the project's .env (KEY=value); never ask for the value in chat.",
	}), nil, nil
}
