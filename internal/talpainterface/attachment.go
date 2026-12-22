package talpainterface

import (
	"context"
	"fmt"
	"time"

	pb "github.com/Networks-it-uc3m/L2S-M/internal/talpainterface/attachmentpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type Operation int

const (
	Lookup Operation = iota
	Ensure
	Detach
)

func Reconcile(ctx context.Context, address string, op Operation, req *pb.Attachment) (*pb.State, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	c := pb.NewAttachmentServiceClient(conn)
	switch op {
	case Lookup:
		return c.Lookup(ctx, req)
	case Ensure:
		return c.Ensure(ctx, req)
	case Detach:
		return c.Detach(ctx, req)
	default:
		return nil, fmt.Errorf("unknown attachment operation")
	}
}
