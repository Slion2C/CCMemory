package hubctl

import "os/exec"

type execChild struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func newExecChild(cmd *exec.Cmd) *execChild {
	return &execChild{cmd: cmd, done: make(chan struct{})}
}

func (c *execChild) Wait() error {
	err := c.cmd.Wait()
	close(c.done)
	return err
}

func (c *execChild) Done() <-chan struct{} {
	return c.done
}
