package lifecycle

import (
	"context"
	"fmt"

	"github.com/Stellar-Technology-Services/kaas/internal/lima"
	"github.com/Stellar-Technology-Services/kaas/internal/sandbox/identity"
)

// LimaProvider adapts *lima.Client directly to lifecycle.Provider — enabling
// KaaS to run Ubuntu VMs with just `limactl` (no Colima wrapper required).
type LimaProvider struct {
	Client *lima.Client
}

// NewLimaProvider wraps a direct Lima client as a Provider.
func NewLimaProvider(client *lima.Client) *LimaProvider {
	if client == nil {
		client = lima.New()
	}
	return &LimaProvider{Client: client}
}

func (p *LimaProvider) Available(context.Context) error {
	return p.Client.Available()
}

func (p *LimaProvider) List(ctx context.Context) ([]Profile, error) {
	list, err := p.Client.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Profile, 0, len(list))
	for _, inst := range list {
		out = append(out, Profile{
			Name:   inst.Name,
			Status: inst.Status,
			Arch:   inst.Arch,
			CPUs:   inst.CPUs,
			Memory: int(inst.Memory / (1024 * 1024)),
			Disk:   int(inst.Disk / (1024 * 1024 * 1024)),
		})
	}
	return out, nil
}

func (p *LimaProvider) Status(ctx context.Context, profile string) (ProviderStatus, error) {
	st, err := p.Client.InstanceStatus(ctx, profile)
	if err != nil {
		return ProviderStatus{}, err
	}
	if st == "" {
		return ProviderStatus{Name: profile, Exists: false}, nil
	}
	return ProviderStatus{Name: profile, Status: st, Exists: true}, nil
}

func (p *LimaProvider) Create(ctx context.Context, spec CreateSpec) (ProviderResult, error) {
	if err := p.Client.Create(ctx, lima.StartOptions{
		Name:    spec.Name,
		CPUs:    spec.CPUs,
		Memory:  spec.Memory,
		Disk:    spec.Disk,
		Arch:    spec.Arch,
		SSHPort: spec.SSHPort,
	}); err != nil {
		return ProviderResult{}, err
	}
	st, err := p.Status(ctx, spec.Name)
	if err != nil {
		return ProviderResult{Profile: spec.Name}, nil
	}
	return ProviderResult{Profile: spec.Name, Status: st}, nil
}

func (p *LimaProvider) Start(ctx context.Context, spec StartSpec) error {
	return p.Client.Start(ctx, spec.Name)
}

func (p *LimaProvider) Stop(ctx context.Context, profile string) error {
	return p.Client.Stop(ctx, profile)
}

func (p *LimaProvider) Delete(ctx context.Context, profile string, force bool) error {
	return p.Client.Delete(ctx, profile, force)
}

func (p *LimaProvider) Clone(ctx context.Context, source, target string, sshPort int) error {
	return p.Client.Clone(ctx, source, target, sshPort)
}

func (p *LimaProvider) SSHConfig(ctx context.Context, profile string) (identity.Endpoint, error) {
	cfg, err := p.Client.SSHConfig(ctx, profile)
	if err != nil {
		return identity.Endpoint{}, err
	}
	if cfg == nil {
		return identity.Endpoint{}, fmt.Errorf("empty ssh-config for %q", profile)
	}
	return identity.Endpoint{
		Host:         cfg.Host,
		Port:         cfg.Port,
		User:         cfg.User,
		IdentityFile: cfg.IdentityFile,
	}, nil
}

func (p *LimaProvider) UsedPorts(ctx context.Context) ([]int, error) {
	return p.Client.UsedSSHPorts(ctx)
}
