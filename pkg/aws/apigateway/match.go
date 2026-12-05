package apigateway

import "strings"

// routeNode is one level of an API's resource tree, for matching requests.
type routeNode struct {
	id       string // the resource's id; "" for a level no resource names
	path     string
	literals map[string]*routeNode
	param    *routeNode // {name}
	paramKey string
	greedy   *routeNode // {name+}
	greedyKy string
}

// resourceRef names a resource by its full path.
type resourceRef struct{ ID, Path string }

// buildRoutes makes the matching tree from an API's resources.
func buildRoutes(resources []resourceRef) *routeNode {
	root := &routeNode{literals: map[string]*routeNode{}}
	for _, r := range resources {
		node := root
		for _, seg := range splitPath(r.Path) {
			switch {
			case strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "+}"):
				if node.greedy == nil {
					node.greedy = &routeNode{literals: map[string]*routeNode{}}
				}
				node.greedyKy = seg[1 : len(seg)-2]
				node = node.greedy
			case strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}"):
				if node.param == nil {
					node.param = &routeNode{literals: map[string]*routeNode{}}
				}
				node.paramKey = seg[1 : len(seg)-1]
				node = node.param
			default:
				next := node.literals[seg]
				if next == nil {
					next = &routeNode{literals: map[string]*routeNode{}}
					node.literals[seg] = next
				}
				node = next
			}
		}
		node.id, node.path = r.ID, r.Path
	}
	return root
}

func splitPath(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// match finds the resource for a request path. At each level an exact
// segment beats a {param}, which beats a {proxy+} that takes the rest.
func (n *routeNode) match(path string) (resourceRef, map[string]string, bool) {
	params := map[string]string{}
	node := n.walk(splitPath(path), params)
	if node == nil {
		return resourceRef{}, nil, false
	}
	return resourceRef{node.id, node.path}, params, true
}

func (n *routeNode) walk(segs []string, params map[string]string) *routeNode {
	if len(segs) == 0 {
		if n.id != "" {
			return n
		}
		return nil
	}
	if next := n.literals[segs[0]]; next != nil {
		if found := next.walk(segs[1:], params); found != nil {
			return found
		}
	}
	if n.param != nil {
		if found := n.param.walk(segs[1:], params); found != nil {
			params[n.paramKey] = segs[0]
			return found
		}
	}
	if n.greedy != nil && n.greedy.id != "" {
		params[n.greedyKy] = strings.Join(segs, "/")
		return n.greedy
	}
	return nil
}
