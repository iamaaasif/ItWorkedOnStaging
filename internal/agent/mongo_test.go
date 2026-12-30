package agent

import (
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func mongoDoc(text string) bson.D {
	d := bson.D{}
	if err := bson.UnmarshalExtJSON([]byte(text), false, &d); err != nil {
		panic(err)
	}
	return d
}

func TestMongoFilter(t *testing.T) {
	for text, ok := range map[string]bool{
		"": true, " ": true, `{}`: true, `{"a": {"$gt": 1}}`: true, `{"at": {"$gte": {"$date": "2026-01-01T00:00:00Z"}}}`: true,
		`{"$where": "1"}`: false, `{"a": [{"b": {"$function": {}}}]}`: false, `{"$expr": {"$accumulator": {}}}`: false, `{a: 1}`: false, `[1]`: false,
	} {
		if _, err := mongoFilter(text); (err == nil) != ok {
			t.Errorf("%s: %v", text, err)
		}
	}
}
