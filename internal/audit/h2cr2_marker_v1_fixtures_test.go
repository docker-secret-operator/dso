//go:build unix

package audit

// Previous DEVELOPMENT marker format 1 fixtures (H2-C and H2-C-R1), kept unchanged: format 2 must reject
// them explicitly, never reinterpret or migrate them.
const (
	markerV1New      = `{"format":1,"ledger":{"dev":2049,"ino":131077,"origin":"new"},"schema":{"version":1,"activation":"none"},"checkpoint":{"seq":0,"hash":"0000000000000000000000000000000000000000000000000000000000000000"},"check":"fcdbff8641da0d5db749002d7a617e699fa125b8eff8548e3990570c734443e2"}`
	markerV1Full     = `{"format":1,"ledger":{"dev":2049,"ino":131077,"origin":"legacy"},"schema":{"version":2,"activation":"done"},"checkpoint":{"seq":5,"hash":"8e9a6fdd5fdf87b125c9a07bc913964a8baa7c9d519f3d158085d43e06dcd249"},"incident":{"id":"fedcba9876543210fedcba9876543210","state":"open","severity":"broken","reason":"sync_failed","registry":1},"last_ack":"0123456789abcdef0123456789abcdef","check":"4636ae9e5c3eb1ed65240bd44717f4c4b150667bb0b831ea05d0eb64a29c08ba"}`
	markerV1Recovery = `{"format":1,"ledger":{"dev":2049,"ino":131077,"origin":"new"},"schema":{"version":1,"activation":"none"},"checkpoint":{"seq":0,"hash":"0000000000000000000000000000000000000000000000000000000000000000"},"incident":{"id":"fedcba9876543210fedcba9876543210","state":"open","severity":"degraded","reason":"torn_tail_recovered","registry":1,"after_seq":2,"recovery":{"offset":516,"length":34,"sha256":"d62b92437e1d03ac0765031e6f2f7f866d73552cdcab84fcda23bc4dfb5a8aaf","prev_seq":2}},"check":"0000000000000000000000000000000000000000000000000000000000000000"}`
)
