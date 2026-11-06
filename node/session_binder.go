package node

type sessionBinder func(resource string, params []byte, leaseID string) ([]byte, error)

var sessionBinders = make(map[string]sessionBinder)

func registerSessionBinder(adapter string, bind sessionBinder) {
	sessionBinders[adapter] = bind
}

func bindSession(inv Invoker, resource string, params []byte, leaseID string) ([]byte, error) {
	adapter := resource
	if declarer, ok := inv.(declSource); ok {
		adapter = declarer.Decl().Name
	}
	bind := sessionBinders[adapter]
	if bind == nil {
		return params, nil
	}
	return bind(resource, params, leaseID)
}
