package node

type finishStage struct{}

func (finishStage) name() string { return "finish" }

func (finishStage) run(env *callEnv) error {
	return nil
}
