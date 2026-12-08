package presence

import "encoding/json"

// remarshal turns a decoded JSON value (tenant metadata) into a typed one.
func remarshal(in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}
