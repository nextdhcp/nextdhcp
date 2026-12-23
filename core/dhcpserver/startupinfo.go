package dhcpserver

import "fmt"

func getStartupInfo(servers []*Server) string {
	s := ""

	for _, c := range servers {
		s += fmt.Sprintf("\t%s on %s (%s)", c.Network.String(), c.IP, c.iface.Name)
		if c.relayed {
			s += " through relay agents"
		}
		s += "\n"
	}

	if s != "" {
		s = "Serving the following subnets\n" + s
	}

	return s
}
