package node

import "strings"

type sessionBinder func(resource string, params []byte, leaseID string) ([]byte, error)

var sessionBinders = make(map[string]sessionBinder)

func registerSessionBinder(prefix string, bind sessionBinder) {
	sessionBinders[prefix] = bind
}

func bindSession(resource string, params []byte, leaseID string) ([]byte, error) {
	bestPrefix := ""
	var best sessionBinder
	for prefix, bind := range sessionBinders {
		if strings.HasPrefix(resource, prefix) && len(prefix) > len(bestPrefix) {
			bestPrefix = prefix
			best = bind
		}
	}
	if best == nil {
		return params, nil
	}
	return best(resource, params, leaseID)
}
