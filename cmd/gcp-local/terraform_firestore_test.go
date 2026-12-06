package main

func init() {
	for i := range examples {
		if examples[i].dir == "firestore" {
			examples[i].resources += 3
		}
	}
}
