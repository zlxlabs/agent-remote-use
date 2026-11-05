package node

type prepareStage struct{}

func (prepareStage) name() string { return "prepare" }

func (prepareStage) run(env *callEnv) error {
	return nil
}
