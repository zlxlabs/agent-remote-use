package node

type adapterFactory func(dataDir string) Invoker

var adapterFactories = map[string]adapterFactory{}

func registerAdapter(name string, f adapterFactory) { adapterFactories[name] = f }
