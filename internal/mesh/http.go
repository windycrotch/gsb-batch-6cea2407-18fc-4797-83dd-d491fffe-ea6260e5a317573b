package mesh

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// Handler exposes the mesh server over HTTP. Peer deletion requires basic
// authentication; the pairing and sync endpoints are called over the tunnel.
type Handler struct {
	server    *Server
	username  string
	password  string
	authReady bool
}

// NewHandler creates an HTTP handler for the mesh server. Deletion is refused
// unless a username and password are configured.
func NewHandler(server *Server, username, password string) *Handler {
	return &Handler{server: server, username: username, password: password, authReady: username != "" && password != ""}
}

// RegisterRoutes wires the mesh endpoints into a mux.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/peers/v1", h.handleListPeers)
	mux.HandleFunc("DELETE /api/peers/v1/{name}", h.handleDeletePeer)
	mux.HandleFunc("POST /pairing", h.handlePairing)
	mux.HandleFunc("POST /sync", h.handleSync)
}

func (h *Handler) handleListPeers(w http.ResponseWriter, _ *http.Request) {
	peers, err := h.server.ListPeers()
	if err != nil {
		h.writeServerError(w, err)
		return
	}
	type listItem struct {
		Name     string   `json:"name"`
		IP       string   `json:"ip"`
		Metadata Metadata `json:"metadata"`
	}
	items := make([]listItem, 0, len(peers))
	for _, peer := range peers {
		metadata, metadataErr := h.server.MetadataOf(peer.Name)
		if metadataErr != nil {
			h.writeServerError(w, metadataErr)
			return
		}
		items = append(items, listItem{Name: peer.Name, IP: peer.IP, Metadata: metadata})
	}
	h.writeJSON(w, http.StatusOK, items)
}

func (h *Handler) handleDeletePeer(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r) {
		if !h.authReady {
			h.writeJSON(w, http.StatusInternalServerError, errorBody{
				Error: "server misconfiguration: basic authentication is required but not enabled",
			})
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="wormhole"`)
		h.writeJSON(w, http.StatusUnauthorized, errorBody{Error: "unauthorized: invalid credentials"})
		return
	}

	name := r.PathValue("name")
	if name == "" {
		h.writeJSON(w, http.StatusBadRequest, errorBody{Error: "peer name is required"})
		return
	}
	err := h.server.DeletePeer(name)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, ErrPeerNotFound):
		h.writeJSON(w, http.StatusNotFound, errorBody{Error: err.Error()})
	default:
		h.writeJSON(w, http.StatusInternalServerError, errorBody{Error: err.Error()})
	}
}

func (h *Handler) handlePairing(w http.ResponseWriter, r *http.Request) {
	var req PairRequest
	if err := decodeBody(r, &req); err != nil {
		h.writeJSON(w, http.StatusBadRequest, errorBody{Error: err.Error()})
		return
	}
	response, err := h.server.Pair(req)
	switch {
	case err == nil:
		h.writeJSON(w, http.StatusOK, response)
	case errors.Is(err, ErrPeerKeyMismatch):
		h.writeJSON(w, http.StatusConflict, errorBody{Error: err.Error()})
	case errors.Is(err, ErrInvalidRequest):
		h.writeJSON(w, http.StatusBadRequest, errorBody{Error: err.Error()})
	default:
		h.writeServerError(w, err)
	}
}

func (h *Handler) handleSync(w http.ResponseWriter, r *http.Request) {
	var req SyncRequest
	if err := decodeBody(r, &req); err != nil {
		h.writeJSON(w, http.StatusBadRequest, errorBody{Error: err.Error()})
		return
	}
	response, err := h.server.Sync(req)
	switch {
	case err == nil:
		h.writeJSON(w, http.StatusOK, response)
	case errors.Is(err, ErrPeerNotFound), errors.Is(err, ErrStaleSession):
		h.writeJSON(w, http.StatusNotFound, errorBody{Error: err.Error()})
	case errors.Is(err, ErrInvalidRequest):
		h.writeJSON(w, http.StatusBadRequest, errorBody{Error: err.Error()})
	default:
		h.writeServerError(w, err)
	}
}

func (h *Handler) authorized(r *http.Request) bool {
	if !h.authReady {
		return false
	}
	username, password, ok := r.BasicAuth()
	return ok && username == h.username && password == h.password
}

type errorBody struct {
	Error string `json:"error"`
}

func (h *Handler) writeServerError(w http.ResponseWriter, err error) {
	h.writeJSON(w, http.StatusInternalServerError, errorBody{Error: err.Error()})
}

func (h *Handler) writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body == nil {
		return
	}
	_ = json.NewEncoder(w).Encode(body)
}

func decodeBody(r *http.Request, target any) error {
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return errors.New("empty request body")
	}
	if err := json.Unmarshal(data, target); err != nil {
		return err
	}
	return nil
}
