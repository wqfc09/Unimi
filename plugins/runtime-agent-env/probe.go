package agentenv

import (
	"os"
	"path/filepath"
	"time"

	role "github.com/wqfc09/unimi/core/contract/roles/agentenv"
	"github.com/wqfc09/unimi/core/contract/roles/model"
)

// PrepareProbeEnvironment 仅渲染能力预检配置，不签发授权，不连接模型或创建 SDK 会话。
// root 由可信调用者新建并独占；只有确认预检进程停止后才能调用 cleanup。
func PrepareProbeEnvironment(root string) (spec role.EnvSpec, cleanup func() error, err error) {
	cleanup = func() error { return removeRunDirectory(root) }
	configDir, sessions := filepath.Join(root, "pi"), filepath.Join(root, "sessions")
	spec.Home = filepath.Join(sessions, "home")
	for _, path := range []string{configDir, sessions, spec.Home} {
		if err = os.Mkdir(path, 0700); err != nil {
			return spec, cleanup, err
		}
	}
	endpoint := model.Endpoint{BaseURL: "http://127.0.0.1:1/v1", Proto: protoResponses, Token: "unimi-probe-only", ExpiresAt: time.Now().Add(time.Minute)}
	data, err := piModelsFile(endpoint, defaultRoute)
	if err != nil {
		return spec, cleanup, err
	}
	if err = writePiModelFile(configDir, data); err != nil {
		return spec, cleanup, err
	}
	skillDir, skills, err := installSkills(root)
	if err != nil {
		return spec, cleanup, err
	}
	spec.Skills = skills
	spec.Paths = []role.PathSpec{{Path: configDir, Mode: role.PathReadWrite}, {Path: skillDir, Mode: role.PathReadOnly}, {Path: sessions, Mode: role.PathReadWrite}, {Path: spec.Home, Mode: role.PathReadWrite}}
	spec.Driver = role.DriverConfig{Files: map[string]string{"models.json": string(data)}, Env: map[string]string{
		"PI_CODING_AGENT_DIR": configDir, "PI_CODING_AGENT_SESSION_DIR": sessions,
		"UNIMI_MODEL_PROVIDER": modelProvider, "UNIMI_MODEL_ID": defaultRoute,
		"UNIMI_MODEL_ROUTE": defaultRoute, "UNIMI_MODEL_PROTO": endpoint.Proto,
		"UNIMI_MODEL_API": modelAPI(endpoint.Proto), "UNIMI_MODEL_REASONING": modelReasoning,
		"UNIMI_MODEL_BASE_URL": endpoint.BaseURL,
		modelKeyEnv:            endpoint.Token,
	}}
	return spec, cleanup, nil
}
