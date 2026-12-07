package devinit

import (
	"context"
	"fmt"
)

func SetRuntime(ctx context.Context, repoRoot string, apiPort, webPort int, apiServerPorts ...int) error {
	repoRoot, err := filepathEvalSymlinks(repoRoot)
	if err != nil {
		return err
	}
	unlock, err := acquireInitLock(generatedDir(repoRoot))
	if err != nil {
		return err
	}
	defer unlock()
	return setRuntimeLocked(ctx, repoRoot, apiPort, webPort, apiServerPorts)
}

func setRuntimeLocked(ctx context.Context, repoRoot string, apiPort, webPort int, apiServerPorts []int) error {
	binding, found, err := LoadBinding(envFilePath(repoRoot))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("environment is not bound (no .run/env.json)")
	}
	base, err := loadBaseConfig(repoRoot)
	if err != nil {
		return err
	}
	layout, err := NewLayout(binding, repoRoot)
	if err != nil {
		return err
	}
	state, found, err := LoadState(layout.StateFile)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("environment state %s is missing; rerun dev-init", layout.StateFile)
	}
	runtime := RuntimePorts{APIPort: apiPort, WebPort: webPort, APIServerPorts: clonePorts(apiServerPorts)}
	if state.Runtime != nil {
		if runtime.APIPort == 0 {
			runtime.APIPort = state.Runtime.APIPort
		}
		if len(runtime.APIServerPorts) == 0 {
			runtime.APIServerPorts = clonePorts(state.Runtime.APIServerPorts)
		}
		if runtime.WebPort == 0 {
			runtime.WebPort = state.Runtime.WebPort
		}
		runtime.RedisPort = state.Runtime.RedisPort
	}
	if err := ensureListenerPorts(binding, &runtime); err != nil {
		return err
	}
	stackPorts, err := EnsureStack(ctx, repoRoot, binding, &runtime)
	if err != nil {
		return err
	}
	runtime.APIPort = stackPorts.APIPort
	runtime.APIServerPorts = stackPorts.APIServerPorts
	runtime.PGPort = stackPorts.PGPort
	runtime.RedisPort = stackPorts.RedisPort
	runtime.NATSPort = stackPorts.NATSPort
	runtime.NATSPort2 = stackPorts.NATSPort2
	runtime.NATSPort3 = stackPorts.NATSPort3
	runtime.MinIOPort = stackPorts.MinIOPort
	runtime.OpenObservePort = stackPorts.OpenObservePort
	runtime.E2BPort = stackPorts.E2BPort
	spec, err := LoadSpec(binding.InitFile)
	if err != nil {
		return err
	}
	_, found, err = LoadCredentials(layout.CredentialsFile)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("credentials %s are missing; cannot regenerate the environment config", layout.CredentialsFile)
	}
	if err := GenerateConfig(baseConfigPath(repoRoot), layout, base, spec, state, runtime); err != nil {
		return err
	}
	state.Runtime = &runtime
	return SaveState(layout, state)
}

func ensureListenerPorts(binding EnvBinding, runtime *RuntimePorts) error {
	var err error
	if runtime.APIPort == 0 {
		ports, probeErr := ProbeFreePorts(apiPortScanBase+portScanOffset(binding), 1, runtime.APIServerPorts...)
		if probeErr != nil {
			return probeErr
		}
		runtime.APIPort = ports[0]
	}
	if err = ensureAPIServerPorts(binding, runtime); err != nil {
		return err
	}
	if runtime.WebPort == 0 {
		runtime.WebPort, err = ProbeFreePort(webPortScanBase)
	}
	return err
}
