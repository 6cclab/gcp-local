package storage

// ObjectNames lists live objects with the given prefix.
func (s *Service) ObjectNames(bucket, prefix string) ([]string, error) {
	objects, err := s.ListObjects(bucket, prefix, false)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(objects))
	for _, object := range objects {
		names = append(names, object.Name)
	}
	return names, nil
}
