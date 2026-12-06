package main

func init() {
	for i := range examples {
		if examples[i].dir == "storage" {
			examples[i].resources += 7
			examples[i].imports = append(examples[i].imports,
				importCheck{"google_storage_folder.incoming", "my-project-hierarchical/incoming/", []string{`"incoming/"`}})
			return
		}
	}
}
