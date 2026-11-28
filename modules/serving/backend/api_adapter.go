package backend

import "net/http"

var _ ServerInterface = (*Module)(nil)

func (m *Module) ListDeployments(w http.ResponseWriter, r *http.Request)     { m.list(w, r) }
func (m *Module) CreateDeployment(w http.ResponseWriter, r *http.Request)    { m.create(w, r) }
func (m *Module) PlanDeployment(w http.ResponseWriter, r *http.Request)      { m.plan(w, r) }
func (m *Module) GetDeployment(w http.ResponseWriter, r *http.Request, _ ID) { m.get(w, r) }
func (m *Module) ListLaunchProfiles(w http.ResponseWriter, r *http.Request, digest string) {
	m.listLaunchProfiles(w, r, digest)
}
func (m *Module) CreateLaunchProfile(w http.ResponseWriter, r *http.Request, digest string) {
	m.createLaunchProfile(w, r, digest)
}
func (m *Module) UpdateLaunchProfile(w http.ResponseWriter, r *http.Request, id string) {
	m.updateLaunchProfile(w, r, id)
}
func (m *Module) DeleteLaunchProfile(w http.ResponseWriter, r *http.Request, id string) {
	m.deleteLaunchProfile(w, r, id)
}
func (m *Module) DeploymentLogs(w http.ResponseWriter, r *http.Request, _ ID, _ DeploymentLogsParams) {
	m.logs(w, r)
}
func (m *Module) StopDeployment(w http.ResponseWriter, r *http.Request, _ ID)  { m.stop(w, r) }
func (m *Module) StartDeployment(w http.ResponseWriter, r *http.Request, _ ID) { m.start(w, r) }
func (m *Module) DeleteDeployment(w http.ResponseWriter, r *http.Request, _ ID) {
	m.deleteDeployment(w, r)
}
func (m *Module) VerifyDeployment(w http.ResponseWriter, r *http.Request, _ ID) { m.verify(w, r) }
func (m *Module) ListDeploymentTelemetry(w http.ResponseWriter, r *http.Request) {
	m.listDeploymentTelemetry(w, r)
}
func (m *Module) GetDeploymentTelemetry(w http.ResponseWriter, r *http.Request, _ ID, _ GetDeploymentTelemetryParams) {
	m.deploymentTelemetry(w, r)
}
func (m *Module) ListDeploymentGroups(w http.ResponseWriter, r *http.Request)  { m.listGroups(w, r) }
func (m *Module) CreateDeploymentGroup(w http.ResponseWriter, r *http.Request) { m.createGroup(w, r) }
func (m *Module) GetDeploymentGroup(w http.ResponseWriter, r *http.Request, _ ID) {
	m.getGroup(w, r)
}
func (m *Module) StartDeploymentGroup(w http.ResponseWriter, r *http.Request, _ ID) {
	m.startGroup(w, r)
}
func (m *Module) StopDeploymentGroup(w http.ResponseWriter, r *http.Request, _ ID) {
	m.stopGroup(w, r)
}
func (m *Module) DeleteDeploymentGroup(w http.ResponseWriter, r *http.Request, _ ID) {
	m.deleteGroup(w, r)
}
