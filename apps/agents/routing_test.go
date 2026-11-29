func TestSelectGPU(t *testing.T) {
	tests := []struct {
		name     string
		gpus     []*GPU
		req      *Request
		expected *GPU
	}{
		{
			name: "Cache hit priority",
			gpus: []*GPU{
				{ID: "gpu1", Load: 50, Cache: map[string]bool{"key1": true}},
				{ID: "gpu2", Load: 30},
			},
			req: &Request{Context: map[string]interface{}{"cache_key": "key1"}},
			expected: &GPU{ID: "gpu1", Load: 50, Cache: map[string]bool{"key1": true}},
		},
		{
			name: "Least-loaded with cache utilization",
			gpus: []*GPU{
				{ID: "gpu1", Load: 50, CacheUtilization: 0.8},
				{ID: "gpu2", Load: 30, CacheUtilization: 0.2},
			},
			req:      &Request{},
			expected: &GPU{ID: "gpu2", Load: 30, CacheUtilization: 0.2},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &router{gpus: tt.gpus}
			gpu, err := r.selectGPU(context.Background(), tt.req)
			assert.NoError(t, err)
			assert.Equal(t, tt.expected.ID, gpu.ID)
		})
	}
}