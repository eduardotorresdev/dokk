package swarm

import (
	"bufio"
	"context"
	"io"
	"log"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Coleta contínua: um follow de `docker service logs` por serviço, enquanto
// o dokk roda, gravando cada linha no logstore. Sem --raw o Docker prefixa
// cada linha com "<serviço>.<slot>.<id da task>@<nó>", que é de onde sai a
// versão que a escreveu.
//
// Retomada (ao subir o dokk ou quando o follow cai): o follow recomeça com
// --since no começo da janela mais antiga das marcas (com folga; o --since é
// inclusivo) e cada linha reenviada que já está gravada é descartada (ver
// logMark e logResume.seen). O que não dá para garantir está no README.

// logTask é o que o coletor precisa saber de uma task que o Docker guarda.
type logTask struct{ Image, Created string }

// logTasks lista as tasks do serviço (rodando ou não) com a imagem
// (sem o digest) e criação.
func (c *Client) logTasks(ctx context.Context, service string) (map[string]logTask, error) {
	out, err := c.Runner.Run(ctx, "docker", "service", "ps", "-q", "--no-trunc", service)
	if err != nil {
		return nil, err
	}
	tasks := map[string]logTask{}
	ids := strings.Fields(out)
	if len(ids) == 0 {
		return tasks, nil
	}
	out, err = c.Runner.Run(ctx, "docker", append([]string{"inspect", "--type", "task", "--format", "{{.ID}} {{json .CreatedAt}} {{.Spec.ContainerSpec.Image}}"}, ids...)...)
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) == 3 {
			image, _, _ := strings.Cut(f[2], "@")
			tasks[f[0]] = logTask{Image: image, Created: strings.Trim(f[1], `"`)}
		}
	}
	return tasks, nil
}

// parseServiceLog separa "<horário> <serviço>.<slot>.<task>@<nó>   | <texto>".
func parseServiceLog(raw string) (l LogLine, ok bool) {
	ts, rest, _ := strings.Cut(raw, " ")
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return l, false
	}
	prefix, rest, _ := strings.Cut(rest, " ")
	name, _, hasNode := strings.Cut(prefix, "@")
	rest, hasBar := strings.CutPrefix(strings.TrimLeft(rest, " "), "|")
	dot := strings.LastIndex(name, ".")
	if !hasNode || !hasBar || dot < 0 {
		return l, false
	}
	l.Task = name[dot+1:]
	if slot := strings.LastIndex(name[:dot], "."); slot >= 0 {
		l.Slot = name[slot+1 : dot]
	}
	if l.Task == "" || l.Slot == "" {
		return l, false
	}
	l.Time = t.UTC().Format(logTimeFmt)
	l.Text = strings.TrimPrefix(rest, " ")
	return l, true
}

// followCmd roda o docker e entrega cada linha (stdout e stderr juntos, na
// ordem em que o docker escreve) até o processo acabar ou o contexto, que o
// mata, terminar.
func followCmd(ctx context.Context, args []string, line func(string)) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	ownGroup(cmd)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	readCapped(out, logMaxLine+1024, line)
	return cmd.Wait()
}

// readCapped entrega linha a linha sem nunca guardar mais que limit bytes de
// uma: o excesso de uma linha gigante é lido e descartado (um Scanner
// pararia nela, e o follow voltaria a ela para sempre).
func readCapped(r io.Reader, limit int, line func(string)) {
	br := bufio.NewReaderSize(r, 64<<10)
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if room := limit - len(buf); room > 0 {
			buf = append(buf, chunk[:min(len(chunk), room)]...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(buf) > 0 {
			line(strings.TrimRight(string(buf), "\r\n"))
		}
		buf = buf[:0]
		if err != nil {
			return
		}
	}
}

// followOnce é uma sessão de follow do serviço: retoma de onde o disco
// parou e grava até o follow acabar.
func (c *Client) followOnce(ctx context.Context, service string, lr *logRef) error {
	tasks, err := c.logTasks(ctx, service)
	if err != nil {
		tasks = nil // sem a lista: retoma só pelas marcas
	}
	resume, since, err := lr.resume(tasks)
	if err != nil {
		return err
	}
	args := []string{"service", "logs", "--timestamps", "--no-trunc", "--follow"}
	if since != "" {
		args = append(args, "--since", since)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var werr error
	follow := c.logFollow
	if follow == nil {
		follow = followCmd
	}
	err = follow(ctx, append(args, service), func(raw string) {
		l, ok := parseServiceLog(StripANSI(raw))
		if !ok || werr != nil || resume.seen(l.Task, l.Time, l.Text) {
			return
		}
		t, known := tasks[l.Task]
		if !known {
			// Task nova (deploy, restart): relê a lista uma vez por task.
			if fresh, err := c.logTasks(ctx, service); err == nil {
				tasks = fresh
			} else if tasks == nil {
				tasks = map[string]logTask{}
			}
			if t, known = tasks[l.Task]; !known {
				tasks[l.Task] = logTask{}
			}
		}
		l.Image = t.Image
		if werr = lr.append(l); werr != nil {
			cancel() // lote não gravado (disco cheio etc.): para e retoma pelas marcas, sem pular linha
		}
	})
	if werr != nil {
		return werr
	}
	return err
}

// collectService mantém o follow do serviço de pé, com espera crescente
// entre as quedas, até o contexto acabar ou o log do ambiente ser removido.
func (c *Client) collectService(ctx context.Context, service string, r Ref) {
	lr := c.logRef(r)
	wait := time.Second
	for {
		started := time.Now()
		err := c.followOnce(ctx, service, lr)
		lr.mu.Lock()
		gone := lr.gone
		lr.mu.Unlock()
		if gone || ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			wait = time.Second
		}
		log.Printf("logs: follow de %s caiu (%v); retomando em %v", service, err, wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(2*wait, 30*time.Second)
	}
}

// CollectLogs roda até o contexto acabar: a cada every confere os serviços
// (pelos labels dokk.app/dokk.env; o coletor é do serviço, pelo ID, então um
// ambiente recriado com o mesmo nome ganha outro), sobe o coletor dos novos,
// para o dos removidos e aplica a política de retenção.
func (c *Client) CollectLogs(ctx context.Context, every time.Duration) {
	// Um coletor por diretório de dados: um segundo dokk no mesmo -data (um
	// restart que se sobrepõe ao anterior) gravaria as mesmas linhas de novo.
	// Ele espera aqui até o primeiro sair.
	if _, err := c.logsDB(); err != nil {
		log.Printf("logs: coleta desligada: %v", err)
		return
	}
	unlock, err := Flock(filepath.Join(c.DataDir, LogsFile+".lock"))
	if err != nil {
		log.Printf("logs: coleta desligada: %v", err)
		return
	}
	defer unlock()
	running := map[string]context.CancelFunc{}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		c.PruneLogs()
		c.mu.Lock()
		snap := c.snap
		c.mu.Unlock()
		if snap == nil {
			// O Monitor ainda não coletou (ou não existe): lista aqui.
			snap, _ = c.services(ctx)
		}
		if snap != nil {
			seen := map[string]bool{}
			for _, s := range snap.services {
				r := s.ref()
				if !r.Valid() || s.ID == "" {
					continue
				}
				seen[s.ID] = true
				if running[s.ID] == nil {
					sctx, cancel := context.WithCancel(ctx)
					running[s.ID] = cancel
					go c.collectService(sctx, s.Spec.Name, r)
				}
			}
			for id, cancel := range running {
				if !seen[id] {
					cancel()
					delete(running, id)
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// FollowLogs entrega a última página persistida (até n linhas) e depois
// cada linha nova, até o contexto acabar. Lê do logs.db: o que aparece é o
// que o coletor já gravou (com até logBatchEvery de atraso), de qualquer
// versão da app.
func (c *Client) FollowLogs(ctx context.Context, r Ref, n int, first func(LogView), line func(LogLine)) error {
	page, pos, err := c.readLogs(r, "", n)
	if err != nil {
		return err
	}
	view, err := c.logView(r, page)
	if err != nil {
		return err
	}
	first(view)
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			pos = c.readLogForward(r, pos, line)
		}
	}
}
