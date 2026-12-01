package epic

func Ready(p Plan, integrated map[string]bool) map[string]bool {
	ready := map[string]bool{}
	for _, n := range p.Nodes {
		ready[n.Key] = !integrated[n.Key]
	}
	for _, e := range p.Edges {
		if !integrated[e.Predecessor] {
			ready[e.Successor] = false
		}
	}
	return ready
}
