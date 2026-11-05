package node

import "github.com/zlxlabs/agent-remote-use/proto"

type callEnv struct {
	CallID     string
	DispatchID string
	LeaseID    string
	Device     string
	Resource   string
	Tool       string
	Params     []byte
	Result     []byte
	n          *Node
}

type stage interface {
	name() string
	run(*callEnv) error
}

type pipeline struct {
	stages []stage
}

func defaultPipeline() *pipeline {
	return &pipeline{stages: []stage{
		authorizeStage{},
		prepareStage{},
		invokeStage{},
		finishStage{},
	}}
}

func (p *pipeline) run(env *callEnv) error {
	for _, s := range p.stages {
		proto.Log(env.CallID, env.LeaseID, env.Device, "stage "+s.name())
		if err := s.run(env); err != nil {
			return err
		}
	}
	return nil
}
