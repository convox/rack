package aws

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/convox/rack/pkg/structs"
	docker "github.com/fsouza/go-dockerclient"
)

var (
	registryAuthTimeout = 20 * time.Second
	registryDockerHost  = "unix:///var/run/docker.sock"
)

func (p *Provider) RegistryAdd(server, username, password string) (*structs.Registry, error) {
	log := Logger.At("RegistryAdd").Namespace("server=%q username=%q", server, username).Start()

	if server == "" {
		return nil, fmt.Errorf("server must not be blank")
	}

	if username == "" {
		return nil, fmt.Errorf("username must not be blank")
	}

	if password == "" {
		return nil, fmt.Errorf("password must not be blank")
	}

	dc, err := docker.NewClient(registryDockerHost)
	if err != nil {
		return nil, err
	}

	// validate login
	switch {
	case regexpECRHost.MatchString(server):
		system, err := p.describeStack(p.Rack)
		if err != nil {
			return nil, err
		}
		stackID := regexpStackID.FindStringSubmatch(*system.StackId)
		if len(stackID) < 3 {
			return nil, fmt.Errorf("invalid stack id %s", *system.StackId)
		}
		accountID := stackID[2]
		host := fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", accountID, p.Region)

		if host == server {
			return nil, fmt.Errorf("can't add the rack's internal registry: %s", server)
		}

		if _, _, err := p.authECR(server, username, password); err != nil {
			return nil, fmt.Errorf("unable to authenticate")
		}
	case p.PrivateBuild:
		// Don't authenticate the registry if PrivateBuild is enabled.  Keeps all registry access on the Build Cluster rather than the main Rack.
	default:
		errch := make(chan error, 1)

		go func() {
			_, err := dc.AuthCheck(&docker.AuthConfiguration{
				ServerAddress: server,
				Username:      username,
				Password:      password,
			})
			errch <- err
		}()

		select {
		case err := <-errch:
			if err != nil {
				return nil, fmt.Errorf("unable to authenticate")
			}
		case <-time.After(registryAuthTimeout):
			return nil, fmt.Errorf("unable to authenticate")
		}
	}

	r := structs.Registry{
		Server:   server,
		Username: username,
		Password: password,
	}

	data, err := json.Marshal(r)
	if err != nil {
		return nil, log.Error(err)
	}

	id := legacyServerIdentifier(server)

	if err := p.SettingPut("system/registries/"+id, string(data)); err != nil {
		return nil, log.Error(err)
	}

	registry := &structs.Registry{
		Server:   server,
		Username: username,
		Password: password,
	}

	return registry, log.Success()
}

func (p *Provider) RegistryRemove(server string) error {
	log := Logger.At("RegistryRemove").Namespace("server=%q", server).Start()

	id := legacyServerIdentifier(server)
	key := "system/registries/" + id

	if _, err := p.SettingExists(key); err != nil {
		return log.Error(errorNotFound(fmt.Sprintf("registry not found: %s", server)))
	}

	if err := p.SettingDelete(key); err != nil {
		return log.Error(err)
	}

	return log.Success()
}

func (p *Provider) RegistryList() (structs.Registries, error) {
	log := Logger.At("RegistryList").Start()

	objects, err := p.SettingList(structs.SettingListOptions{Prefix: "system/registries/"})
	if err != nil {
		return nil, log.Error(err)
	}

	registries := structs.Registries{}

	for _, o := range objects {
		data, err := p.SettingGet(o)
		if err != nil {
			return nil, log.Error(err)
		}

		var reg structs.Registry

		if err := json.Unmarshal([]byte(data), &reg); err != nil {
			return nil, log.Error(err)
		}

		registries = append(registries, reg)
	}

	sort.Sort(registries)

	return registries, log.Success()
}

var hashOfNothing = sha256.New().Sum(nil)

// legacyServerIdentifier generates a hex string from a server.
// This format is suboptimal, but it must be preserved for compatibility reasons
// as deviation from this format would orphan registry settings.
// This function exist to make the behavior more apparent.
func legacyServerIdentifier(server string) string {
	return fmt.Sprintf("%x", append([]byte(server), hashOfNothing[:]...))
}
