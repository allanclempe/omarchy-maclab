package server

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/omacom/omarchy-maclab/internal/api"
)

// hDisplay sets a Lab-owned Mac's display power mode (auto, on, or off)
// through lab-agent without changing Omarchy or Hyprland settings.
func (s *Server) hDisplay(w http.ResponseWriter, r *http.Request) {
	v := s.devOr404(w, r)
	if v == nil {
		return
	}
	var a api.DisplayArgs
	if err := json.NewDecoder(r.Body).Decode(&a); err != nil {
		httpErr(w, 400, "send {\"mode\": \"auto|on|off\"}")
		return
	}
	if a.Mode == "" {
		a.Mode = api.DisplayAuto
	}
	if !api.ValidDisplayMode(a.Mode) {
		httpErr(w, 400, "mode must be auto, on, or off")
		return
	}
	snap := v.snapshot()
	if snap.IsVolunteer() {
		httpErr(w, 409, "a Volunteer's Mac manages its own display")
		return
	}
	p := leaser(r)
	if err := s.fence(v, p, fenceDisplay); err != nil {
		httpErr(w, statusOf(err), "%v", err)
		return
	}
	if !v.alive() {
		httpErr(w, 409, "%s is offline", snap.Name)
		return
	}
	v.mu.Lock()
	uerr := v.updatingRefusalLocked("display power was not changed")
	v.mu.Unlock()
	if uerr != nil {
		httpErr(w, statusOf(uerr), "%v", uerr)
		return
	}
	var res api.DisplayResult
	if err := v.call(r.Context(), api.CmdDisplay, "", a, 20*time.Second, &res); err != nil {
		httpErr(w, statusOf(err), "%v", err)
		return
	}
	writeJSON(w, res)
}
