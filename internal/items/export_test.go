package items

// LandOnce runs the loop's landing pass and waits for it.
func (h *Handlers) LandOnce() { h.landPass(h.context(), true) }
