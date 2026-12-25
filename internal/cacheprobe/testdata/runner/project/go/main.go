package main

import (
	"fmt"

	"k8s.io/client-go/kubernetes"
)

func main() { fmt.Println(kubernetes.NewForConfig) }
